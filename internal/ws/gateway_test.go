package ws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/orbit/orbit/internal/core"
)

type nopRouter struct{}

func (nopRouter) HandleMessage(context.Context, *Client, core.Envelope) {}
func (nopRouter) HandleDisconnect(context.Context, *Client)             {}

// connectClients starts n real WebSocket connections through an httptest server and
// registers the server side with the gateway. Returned peers are the client ends.
func connectClients(t *testing.T, g *Gateway, n int) []*websocket.Conn {
	t.Helper()
	accepted := make(chan *websocket.Conn, n)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		accepted <- conn
	}))
	t.Cleanup(srv.Close)

	peers := make([]*websocket.Conn, 0, n)
	for i := 0; i < n; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		peer, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		cancel()
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		serverConn := <-accepted
		client := NewClient("client", "user", nil, serverConn, g, nopRouter{}, 8, 0)
		g.Register <- client
		go client.ReadPump()
		go client.WritePump()
		peers = append(peers, peer)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		g.mu.RLock()
		registered := len(g.Clients)
		g.mu.RUnlock()
		if registered == n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("registered %d of %d clients", registered, n)
		}
		time.Sleep(time.Millisecond)
	}
	return peers
}

func TestShutdownClosesWellBehavedClientsWithGoingAway(t *testing.T) {
	g := NewGateway(0)
	go g.Run()
	peers := connectClients(t, g, 20)

	// Read on each peer while Shutdown runs so the close handshake can complete.
	statuses := make(chan error, len(peers))
	for _, peer := range peers {
		go func(peer *websocket.Conn) {
			readCtx, readCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _, err := peer.Read(readCtx)
			readCancel()
			_ = peer.CloseNow()
			statuses <- err
		}(peer)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	g.Shutdown(ctx)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Shutdown with responsive clients took %v, want graceful closes well within the budget", elapsed)
	}

	for i := range peers {
		err := <-statuses
		if status := websocket.CloseStatus(err); status != websocket.StatusGoingAway {
			t.Fatalf("peer %d close status = %v (err %v), want %v", i, status, err, websocket.StatusGoingAway)
		}
	}
}

func TestShutdownForcesUnresponsiveClientsWithinDeadline(t *testing.T) {
	g := NewGateway(0)
	go g.Run()
	// These peers complete the handshake and then never read, so the server's close
	// handshake cannot finish until Shutdown forces the connections closed.
	peers := connectClients(t, g, 30)
	before := runtime.NumGoroutine()

	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	start := time.Now()
	g.Shutdown(ctx)
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("Shutdown took %v, want it bounded by the deadline budget", elapsed)
	}

	for _, peer := range peers {
		_ = peer.CloseNow()
	}
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutines after Shutdown = %d, before = %d", after, before)
	}
}

func TestShutdownWithCancelledContextForcesImmediately(t *testing.T) {
	g := NewGateway(0)
	go g.Run()
	peers := connectClients(t, g, 10)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	g.Shutdown(ctx)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Shutdown with cancelled context took %v, want immediate", elapsed)
	}
	for _, peer := range peers {
		_ = peer.CloseNow()
	}
}
