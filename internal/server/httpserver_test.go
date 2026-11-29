package server

import "testing"

// The listener binds every interface by default and reads headers before
// the token gate, so a slow or idle peer must not be able to hold a
// connection open indefinitely.
func TestHTTPServerHasConnectionTimeouts(t *testing.T) {
	hs := (&Server{}).newHTTPServer()
	if hs.ReadHeaderTimeout <= 0 {
		t.Error("ReadHeaderTimeout must be set")
	}
	if hs.IdleTimeout <= 0 {
		t.Error("IdleTimeout must be set")
	}
	if hs.WriteTimeout != 0 {
		t.Error("WriteTimeout must stay unset: /consumption and /reimport can run long")
	}
}
