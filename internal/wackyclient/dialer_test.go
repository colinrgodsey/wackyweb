package wackyclient

import (
	"context"
	"reflect"
	"testing"
)

func TestTargetCommandArgs(t *testing.T) {
	local := Target{WorkspaceDir: "/tmp/ws"}
	if local.IsRemote() {
		t.Fatal("local target reported IsRemote=true")
	}
	if got := local.CommandArgs(); !reflect.DeepEqual(got, []string{"stdio-serve"}) {
		t.Fatalf("local args = %v, want [stdio-serve]", got)
	}

	wss := Target{
		Remote:    "wss://bridge.example.test/v1/bridge",
		TokenFile: "/etc/wackyweb/remote-token",
	}
	if !wss.IsRemote() {
		t.Fatal("wss target reported IsRemote=false")
	}
	wantWSS := []string{"tcp-bridge", "--remote", "wss://bridge.example.test/v1/bridge", "--token-file", "/etc/wackyweb/remote-token"}
	if got := wss.CommandArgs(); !reflect.DeepEqual(got, wantWSS) {
		t.Fatalf("wss args = %v, want %v", got, wantWSS)
	}

	httpsRPC := Target{
		Remote:    "https://bridge.example.test/v1/rpc",
		TokenFile: "/etc/wackyweb/remote-token",
	}
	wantRPC := []string{"tcp-bridge", "--remote", "https://bridge.example.test/v1/rpc", "--token-file", "/etc/wackyweb/remote-token"}
	if got := httpsRPC.CommandArgs(); !reflect.DeepEqual(got, wantRPC) {
		t.Fatalf("https args = %v, want %v", got, wantRPC)
	}

	mtls := Target{
		Remote:         "192.0.2.10:9090",
		TokenFile:      "/etc/wackyweb/remote-token",
		TLS:            true,
		TLSCA:          "/etc/ca.pem",
		TLSFingerprint: "deadbeef",
		TLSCert:        "/etc/client.crt",
		TLSKey:         "/etc/client.key",
	}
	wantMTLS := []string{
		"tcp-bridge",
		"--remote", "192.0.2.10:9090",
		"--token-file", "/etc/wackyweb/remote-token",
		"--tls",
		"--tls-ca", "/etc/ca.pem",
		"--tls-fingerprint", "deadbeef",
		"--tls-cert", "/etc/client.crt",
		"--tls-key", "/etc/client.key",
	}
	if got := mtls.CommandArgs(); !reflect.DeepEqual(got, wantMTLS) {
		t.Fatalf("mtls args = %v, want %v", got, wantMTLS)
	}

	// Remote command must not set cmd.Dir to a nonexistent workspace.
	d := NewTargetDialer(context.Background(), "wackypub", wss)
	cmd := d.command()
	if cmd.Dir != "" {
		t.Fatalf("remote command Dir = %q, want empty", cmd.Dir)
	}
}
