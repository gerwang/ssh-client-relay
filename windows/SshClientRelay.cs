using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.IO;
using System.Text;
using System.Text.RegularExpressions;
using System.Threading;
using System.Threading.Tasks;

internal static class SshClientRelay
{
    private const string Protocol = "SSH_CLIENT_RELAY_ARGS_V1";
    private const string Version = "0.4.0";

    private sealed class Config
    {
        public string RelayHost;
        public string StdioRelayHost; // optional, default: RelayHost
        public string TargetAlias;
        public string TargetHost;
        public string ExtraTargets = "";
        // Client-facing aliases and the names the relay knows, in order.
        public List<KeyValuePair<string, string>> Targets =
            new List<KeyValuePair<string, string>>();
        public string RemoteHelper = "~/.local/bin/ssh-client-relay-helper";
        public string Ssh = Path.Combine(
            Environment.GetFolderPath(Environment.SpecialFolder.System),
            "OpenSSH", "ssh.exe");
    }

    public static int Main(string[] args)
    {
        try
        {
            if (args.Length == 1 && args[0] == "--version")
            {
                Console.WriteLine("ssh-client-relay " + Version);
                return 0;
            }
            Config config = LoadConfig();
            if (args.Length > 0 && args[0] == "--ssh-stdio")
                return RunStdio(config, args);

            bool useRelay = false;
            KeyValuePair<string, string> selected =
                new KeyValuePair<string, string>();
            string[] forwarded = new string[args.Length];

            // The first argument that names a target selects it. Names of other
            // targets after it belong to the remote command and stay as they are.
            for (int i = 0; i < args.Length; i++)
            {
                if (!useRelay)
                {
                    foreach (KeyValuePair<string, string> target in config.Targets)
                    {
                        if (args[i] == target.Key || args[i] == target.Value)
                        {
                            useRelay = true;
                            selected = target;
                            break;
                        }
                    }
                }
                forwarded[i] = useRelay && args[i] == selected.Key
                    ? selected.Value : args[i];
            }

            return useRelay
                ? RunRelayed(config, forwarded)
                : RunDirect(config.Ssh, args);
        }
        catch (Exception ex)
        {
            Console.Error.WriteLine("ssh-client-relay: " + ex.Message);
            return 70;
        }
    }

    private static Config LoadConfig()
    {
        string configured = Environment.GetEnvironmentVariable(
            "SSH_CLIENT_RELAY_CONFIG");
        string path = String.IsNullOrEmpty(configured)
            ? Path.Combine(Environment.GetFolderPath(
                Environment.SpecialFolder.UserProfile), ".config",
                "ssh-client-relay", "config.windows")
            : configured;

        if (!File.Exists(path))
            throw new FileNotFoundException("configuration not found", path);

        Config config = new Config();
        foreach (string rawLine in File.ReadAllLines(path, Encoding.UTF8))
        {
            string line = rawLine.Trim();
            if (line.Length == 0 || line.StartsWith("#"))
                continue;
            int separator = line.IndexOf('=');
            if (separator < 1)
                throw new InvalidDataException("invalid configuration line: " + rawLine);
            string key = line.Substring(0, separator).Trim();
            string value = line.Substring(separator + 1);
            switch (key)
            {
                case "RELAY_HOST": config.RelayHost = value; break;
                case "STDIO_RELAY_HOST": config.StdioRelayHost = value; break;
                case "TARGET_ALIAS": config.TargetAlias = value; break;
                case "TARGET_HOST": config.TargetHost = value; break;
                case "EXTRA_TARGETS": config.ExtraTargets = value; break;
                case "REMOTE_HELPER": config.RemoteHelper = value; break;
                case "SSH": config.Ssh = value; break;
            }
        }

        if (String.IsNullOrEmpty(config.RelayHost) ||
            String.IsNullOrEmpty(config.TargetAlias) ||
            String.IsNullOrEmpty(config.TargetHost))
            throw new InvalidDataException(
                "RELAY_HOST, TARGET_ALIAS, and TARGET_HOST are required in " + path);
        if (!File.Exists(config.Ssh))
            throw new FileNotFoundException("OpenSSH executable not found", config.Ssh);
        if (!IsSafeRemoteHelper(config.RemoteHelper))
            throw new InvalidDataException(
                "REMOTE_HELPER must be a safe path under ~/: " + config.RemoteHelper);

        config.Targets.Add(new KeyValuePair<string, string>(
            config.TargetAlias, config.TargetHost));
        foreach (string entry in config.ExtraTargets.Split(
            new[] { ' ', '\t' }, StringSplitOptions.RemoveEmptyEntries))
        {
            Match match = Regex.Match(entry,
                @"\A([a-zA-Z0-9_][a-zA-Z0-9_.-]*)=([a-zA-Z0-9_][a-zA-Z0-9_.-]*)\z");
            if (!match.Success)
                throw new InvalidDataException(
                    "EXTRA_TARGETS entries must be ALIAS=HOST: " + entry);
            config.Targets.Add(new KeyValuePair<string, string>(
                match.Groups[1].Value, match.Groups[2].Value));
        }
        return config;
    }

    private static bool IsSafeRemoteHelper(string path)
    {
        if (String.IsNullOrEmpty(path) || !path.StartsWith("~/") ||
            path.EndsWith("/") || path.Contains("//"))
            return false;
        string relative = path.Substring(2);
        foreach (char character in relative)
        {
            bool asciiLetterOrDigit =
                (character >= 'A' && character <= 'Z') ||
                (character >= 'a' && character <= 'z') ||
                (character >= '0' && character <= '9');
            if (!(asciiLetterOrDigit || character == '.' || character == '_' ||
                character == '-' || character == '/'))
                return false;
        }
        foreach (string part in relative.Split('/'))
        {
            if (part.Length == 0 || part == "." || part == "..")
                return false;
        }
        return true;
    }

    // Serves as a ProxyCommand: connects stdin and stdout to the SSH bridge on
    // the relay.
    private static int RunStdio(Config config, string[] args)
    {
        int next = 1;
        string options = "";
        if (args.Length > 3 && args[1] == "--allow" &&
            Regex.IsMatch(args[2], @"\A[a-z]+(,[a-z]+)*\z"))
        {
            options = "--allow " + args[2] + " ";
            next = 3;
        }
        string host = null;
        List<string> aliases = new List<string>();
        foreach (KeyValuePair<string, string> target in config.Targets)
        {
            aliases.Add(target.Key);
            if (host == null && args.Length == next + 1 && args[next] == target.Key)
                host = target.Value;
        }
        if (host == null)
        {
            Console.Error.WriteLine(
                "Usage: ssh-client-relay --ssh-stdio [--allow shell,tcp] TARGET_ALIAS");
            Console.Error.WriteLine(
                "Configured targets: " + String.Join(" ", aliases.ToArray()));
            return 64;
        }
        if (!Regex.IsMatch(host, @"\A[A-Za-z0-9_][A-Za-z0-9_.-]*\z"))
        {
            Console.Error.WriteLine(
                "ssh-client-relay: invalid target host for SSH stdio");
            return 64;
        }
        return RunInherited(config.Ssh, new[] {
            "-x", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
            "-o", "ConnectTimeout=15", "-o", "ClearAllForwardings=yes", "--",
            String.IsNullOrEmpty(config.StdioRelayHost)
                ? config.RelayHost : config.StdioRelayHost,
            config.RemoteHelper + "-stdio " + options + host });
    }

    // Lets ssh use this process's own stdin and stdout. Copying them here does
    // not work when Windows OpenSSH runs this program as its ProxyCommand: it
    // passes overlapped pipes, on which .NET's blocking reads and writes stall.
    private static int RunInherited(string ssh, string[] args)
    {
        using (Process process = new Process())
        {
            process.StartInfo = NewStartInfo(ssh, args, false);
            process.StartInfo.CreateNoWindow = false;
            process.Start();
            process.WaitForExit();
            return process.ExitCode;
        }
    }

    private static int RunDirect(string ssh, string[] args)
    {
        // .NET writes the preamble of this encoding before the redirected input.
        // In a UTF-8 console that is a byte-order mark, which corrupts SSH data.
        if (Console.InputEncoding.GetPreamble().Length > 0)
            Console.InputEncoding = new UTF8Encoding(false);

        using (Process process = new Process())
        {
            process.StartInfo = NewStartInfo(ssh, args, true);
            process.Start();

            Stream childInput = process.StandardInput.BaseStream;
            Task input = StartPump(Console.OpenStandardInput(), childInput, true);
            Task output = StartPump(process.StandardOutput.BaseStream,
                Console.OpenStandardOutput(), false);
            Task error = StartPump(process.StandardError.BaseStream,
                Console.OpenStandardError(), false);

            process.WaitForExit();
            Task.WaitAll(output, error);
            GC.KeepAlive(input);
            return process.ExitCode;
        }
    }

    private static int RunRelayed(Config config, string[] args)
    {
        List<string> outerArgs = new List<string>();
        outerArgs.Add("-x");
        outerArgs.Add("-T");
        AddDynamicForwardBridges(args, outerArgs);
        outerArgs.Add(config.RelayHost);
        outerArgs.Add(config.RemoteHelper);
        using (Process process = new Process())
        {
            process.StartInfo = NewStartInfo(config.Ssh, outerArgs.ToArray(), true);
            process.Start();

            ConsoleCancelEventHandler cancel = delegate(object sender,
                ConsoleCancelEventArgs eventArgs)
            {
                try { if (!process.HasExited) process.Kill(); }
                catch { }
            };
            Console.CancelKeyPress += cancel;

            Stream childInput = process.StandardInput.BaseStream;
            WriteFrame(childInput, args);

            Task input = StartPump(Console.OpenStandardInput(), childInput, true);
            Task output = StartPump(process.StandardOutput.BaseStream,
                Console.OpenStandardOutput(), false);
            Task error = StartPump(process.StandardError.BaseStream,
                Console.OpenStandardError(), false);

            process.WaitForExit();
            Task.WaitAll(output, error);
            Console.CancelKeyPress -= cancel;
            GC.KeepAlive(input);
            return process.ExitCode;
        }
    }

    private static void AddDynamicForwardBridges(
        string[] innerArgs, List<string> outerArgs)
    {
        for (int i = 0; i < innerArgs.Length; i++)
        {
            string spec = null;
            if (innerArgs[i] == "-D" && i + 1 < innerArgs.Length)
            {
                spec = innerArgs[++i];
            }
            else if (innerArgs[i].StartsWith("-D") && innerArgs[i].Length > 2)
            {
                spec = innerArgs[i].Substring(2);
            }

            if (spec == null)
                continue;
            int separator = spec.LastIndexOf(':');
            string port = separator >= 0 ? spec.Substring(separator + 1) : spec;
            int parsedPort;
            if (!Int32.TryParse(port, out parsedPort) ||
                parsedPort < 1 || parsedPort > 65535)
                throw new InvalidDataException(
                    "unsupported dynamic-forward spec: " + spec);

            outerArgs.Add("-L");
            outerArgs.Add(spec + ":127.0.0.1:" + port);
        }
    }

    private static void WriteFrame(Stream stream, string[] args)
    {
        WriteField(stream, Protocol);
        WriteField(stream, args.Length.ToString(
            System.Globalization.CultureInfo.InvariantCulture));
        foreach (string arg in args)
        {
            if (arg.IndexOf('\0') >= 0)
                throw new InvalidDataException("SSH argument contains a NUL byte");
            WriteField(stream, arg);
        }
        stream.Flush();
    }

    private static Task StartPump(
        Stream source, Stream destination, bool closeDestination)
    {
        return Task.Factory.StartNew(delegate
        {
            try
            {
                byte[] buffer = new byte[4096];
                int read;
                while ((read = source.Read(buffer, 0, buffer.Length)) > 0)
                {
                    destination.Write(buffer, 0, read);
                    destination.Flush();
                }
            }
            catch (IOException)
            {
                // The SSH process may close stdin before its caller does.
            }
            finally
            {
                if (closeDestination)
                    try { destination.Close(); } catch { }
            }
        }, CancellationToken.None, TaskCreationOptions.LongRunning,
            TaskScheduler.Default);
    }

    private static void WriteField(Stream stream, string value)
    {
        byte[] bytes = new UTF8Encoding(false).GetBytes(value);
        stream.Write(bytes, 0, bytes.Length);
        stream.WriteByte(0);
    }

    private static ProcessStartInfo NewStartInfo(
        string executable, string[] args, bool redirect)
    {
        ProcessStartInfo info = new ProcessStartInfo();
        info.FileName = executable;
        info.Arguments = JoinArguments(args);
        info.UseShellExecute = false;
        info.CreateNoWindow = true;
        info.RedirectStandardInput = redirect;
        info.RedirectStandardOutput = redirect;
        info.RedirectStandardError = redirect;
        return info;
    }

    // Implements the CommandLineToArgvW quoting rules used by Windows programs.
    private static string JoinArguments(string[] args)
    {
        List<string> quoted = new List<string>();
        foreach (string arg in args)
            quoted.Add(QuoteArgument(arg));
        return String.Join(" ", quoted.ToArray());
    }

    private static string QuoteArgument(string arg)
    {
        if (arg.Length > 0 && arg.IndexOfAny(new[] { ' ', '\t', '\n', '\v', '"' }) < 0)
            return arg;

        StringBuilder result = new StringBuilder("\"");
        int backslashes = 0;
        foreach (char character in arg)
        {
            if (character == '\\')
            {
                backslashes++;
            }
            else if (character == '"')
            {
                result.Append('\\', backslashes * 2 + 1);
                result.Append('"');
                backslashes = 0;
            }
            else
            {
                result.Append('\\', backslashes);
                result.Append(character);
                backslashes = 0;
            }
        }
        result.Append('\\', backslashes * 2);
        result.Append('"');
        return result.ToString();
    }
}
