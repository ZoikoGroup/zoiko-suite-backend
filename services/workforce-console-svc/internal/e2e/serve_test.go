//go:build integration

package e2e

import (
	"net"
	"os"
	"os/signal"
	"testing"

	"net/http/httptest"
)

// TestServeForConsole serves the real service (envelope middleware, handler,
// Postgres store) on 127.0.0.1:8193, the port the console expects, with every
// authorization granted. It exists so the console's client can be exercised
// against the real register when the full stack is not running. It blocks until
// interrupted and is skipped unless WF_SERVE=1.
//
//	WF_SERVE=1 go test -tags=integration -count=1 -run TestServeForConsole -timeout=0 ./internal/e2e/
func TestServeForConsole(t *testing.T) {
	if os.Getenv("WF_SERVE") != "1" {
		t.Skip("set WF_SERVE=1 to serve the register on :8193")
	}
	// boot() starts its own listener; replace it with the fixed port.
	srv := boot(t, authz{})
	srv.Close()
	l, err := net.Listen("tcp", "127.0.0.1:8193")
	if err != nil {
		t.Fatal(err)
	}
	live := httptest.NewUnstartedServer(srv.Config.Handler)
	live.Listener.Close()
	live.Listener = l
	live.Start()
	defer live.Close()
	t.Logf("workforce-console-svc (real handler + Postgres) listening on %s", live.URL)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	<-stop
}
