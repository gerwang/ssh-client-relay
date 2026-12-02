package main

import (
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestSessionRequestAllowed(t *testing.T) {
	subsystem := func(name string) []byte {
		return ssh.Marshal(struct{ Name string }{name})
	}
	for _, test := range []struct {
		name string
		req  ssh.Request
		want bool
	}{
		{"exec", ssh.Request{Type: "exec"}, true},
		{"sftp", ssh.Request{Type: "subsystem", Payload: subsystem("sftp")}, true},
		{"other subsystem", ssh.Request{Type: "subsystem", Payload: subsystem("netconf")}, false},
		{"malformed subsystem", ssh.Request{Type: "subsystem", Payload: []byte("sftp")}, false},
		{"interactive shell", ssh.Request{Type: "shell"}, false},
		{"exit status from client", ssh.Request{Type: "exit-status"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := sessionRequestAllowed(&test.req); got != test.want {
				t.Errorf("sessionRequestAllowed returned %t, want %t", got, test.want)
			}
		})
	}
}
