using System;
using System.IO;
using System.Runtime.InteropServices;
using System.Text;
using System.Threading;

internal static class FakeSsh
{
    [DllImport("kernel32.dll")]
    private static extern IntPtr GetStdHandle(int id);
    [DllImport("kernel32.dll", SetLastError = true)]
    private static extern bool PeekNamedPipe(IntPtr pipe, IntPtr buffer,
        uint size, IntPtr read, out uint available, IntPtr left);

    public static int Main(string[] args)
    {
        string argsPath = Environment.GetEnvironmentVariable("TEST_ARGS");
        string stdinPath = Environment.GetEnvironmentVariable("TEST_STDIN");
        if (String.IsNullOrEmpty(argsPath) || String.IsNullOrEmpty(stdinPath))
            return 64;
        File.WriteAllBytes(argsPath,
            Encoding.UTF8.GetBytes(String.Join("\0", args) + "\0"));
        string banner = Environment.GetEnvironmentVariable("TEST_BANNER");
        if (!String.IsNullOrEmpty(banner))
            return Handshake(banner, stdinPath);
        using (FileStream output = File.Create(stdinPath))
            Console.OpenStandardInput().CopyTo(output);
        Console.Write(Environment.GetEnvironmentVariable("TEST_STDOUT") ??
            "fake-ssh-output");
        return 0;
    }

    // Greets like an SSH server and ends once the client's key exchange, which
    // follows its own greeting, has arrived.
    private static int Handshake(string banner, string stdinPath)
    {
        byte[] greeting = Encoding.ASCII.GetBytes(banner + "\r\n");
        Stream output = Console.OpenStandardOutput();
        output.Write(greeting, 0, greeting.Length);
        output.Flush();
        Stream input = Console.OpenStandardInput();
        byte[] buffer = new byte[65536];
        int count, total = 0;
        // A blocking .NET read stalls on the overlapped pipes of Windows OpenSSH,
        // so read only what has already arrived.
        uint available;
        while (total < 500 && PeekNamedPipe(GetStdHandle(-10), IntPtr.Zero, 0,
            IntPtr.Zero, out available, IntPtr.Zero))
        {
            if (available == 0) { Thread.Sleep(20); continue; }
            count = input.Read(buffer, 0, (int)Math.Min(available, (uint)buffer.Length));
            total += count;
        }
        File.WriteAllText(stdinPath, total.ToString());
        return 0;
    }
}
