package netsafe

import "testing"

// The guarded transport dials destinations itself and ignores HTTPS_PROXY /
// HTTP_PROXY (CHANGELOG, Unreleased). A proxy would also move the dial-time
// check from the destination to the proxy address, so this is pinned: adding
// one must come with a guard for the proxied destination and a new note.
func TestGuardedTransportIgnoresEnvironmentProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid:3128")
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:3128")
	if Transport(nil).Proxy != nil {
		t.Fatal("netsafe.Transport uses a proxy; the dial-time guard would check the proxy, not the destination")
	}
}
