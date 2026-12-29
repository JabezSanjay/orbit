package ws

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/orbit/orbit/internal/metrics"
)

// shutdownCloseWorkers bounds how many connections close in parallel during Shutdown.
const shutdownCloseWorkers = 256

// Gateway manages the active local WebSocket connections.
type Gateway struct {
	Register   chan *Client
	Unregister chan *Client
	Clients    map[*Client]bool
	mu         sync.RWMutex

	maxConnsPerUser int
	userConns       map[string]int // userID -> active connection count

	wg   sync.WaitGroup // tracks registered connections; Done on Unregister
	done chan struct{}  // closed by Shutdown to stop Run()
	once sync.Once      // ensures done is closed exactly once
}

func NewGateway(maxConnsPerUser int) *Gateway {
	return &Gateway{
		Register:        make(chan *Client),
		Unregister:      make(chan *Client),
		Clients:         make(map[*Client]bool),
		maxConnsPerUser: maxConnsPerUser,
		userConns:       make(map[string]int),
		done:            make(chan struct{}),
	}
}

// AllowConnection returns true if the given userID may open another connection.
// A maxConnsPerUser of 0 means no cap (unlimited).
func (g *Gateway) AllowConnection(userID string) bool {
	if g.maxConnsPerUser == 0 {
		return true
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.userConns[userID] < g.maxConnsPerUser
}

func (g *Gateway) Run() {
	for {
		select {
		case <-g.done:
			return
		case client := <-g.Register:
			g.mu.Lock()
			g.Clients[client] = true
			g.userConns[client.UserID]++
			g.wg.Add(1)
			metrics.ActiveConnections.Inc()
			g.mu.Unlock()

		case client := <-g.Unregister:
			g.mu.Lock()
			if _, ok := g.Clients[client]; ok {
				delete(g.Clients, client)
				close(client.Send)
				metrics.ActiveConnections.Dec()
				if g.userConns[client.UserID] > 0 {
					g.userConns[client.UserID]--
				}
				if g.userConns[client.UserID] == 0 {
					delete(g.userConns, client.UserID)
				}
				g.wg.Done()
			}
			g.mu.Unlock()
		}
	}
}

// Shutdown sends a clean WebSocket close frame to every connected client, waits for
// all connections to finish (or ctx to expire), then stops the Run() loop.
func (g *Gateway) Shutdown(ctx context.Context) {
	// Snapshot connected clients under read lock.
	g.mu.RLock()
	clients := make([]*Client, 0, len(g.Clients))
	for c := range g.Clients {
		clients = append(clients, c)
	}
	g.mu.RUnlock()

	graceful, forced := g.closeAll(ctx, clients)

	// Wait for all Unregister events to be processed by Run() (wg.Done per client).
	waitDone := make(chan struct{})
	go func() {
		g.wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-ctx.Done():
	}

	// Stop the Run() loop.
	g.once.Do(func() { close(g.done) })
	log.Printf("WebSocket gateway shutdown: %d closed gracefully, %d forced", graceful, forced)
}

// closeAll sends GoingAway close frames concurrently with a bounded worker pool.
// Graceful closes get at most half of the remaining ctx budget; after that, or when
// ctx is done, every remaining connection is dropped with CloseNow so Shutdown does
// not outlive its deadline.
func (g *Gateway) closeAll(ctx context.Context, clients []*Client) (graceful int, forced int) {
	if len(clients) == 0 {
		return 0, 0
	}
	if ctx.Err() != nil {
		for _, c := range clients {
			c.forceClose()
		}
		return 0, len(clients)
	}

	enforceBudget := false
	var graceBudget time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		enforceBudget = true
		if remaining := time.Until(deadline); remaining > 0 {
			graceBudget = remaining / 2
		}
	}

	var closedGracefully atomic.Int64
	var forcing atomic.Bool
	forceAll := func() {
		if !forcing.CompareAndSwap(false, true) {
			return
		}
		for _, c := range clients {
			c.forceClose()
		}
	}

	stop := make(chan struct{})
	var watcher sync.WaitGroup
	watcher.Add(1)
	go func() {
		defer watcher.Done()
		var timerC <-chan time.Time
		if enforceBudget {
			timer := time.NewTimer(graceBudget)
			defer timer.Stop()
			timerC = timer.C
		}
		select {
		case <-stop:
		case <-ctx.Done():
			forceAll()
		case <-timerC:
			forceAll()
		}
	}()

	sem := make(chan struct{}, shutdownCloseWorkers)
	var workers sync.WaitGroup
	for _, c := range clients {
		workers.Add(1)
		sem <- struct{}{}
		go func(c *Client) {
			defer workers.Done()
			defer func() { <-sem }()
			if forcing.Load() {
				c.forceClose()
				return
			}
			if err := c.closeGracefully(websocket.StatusGoingAway, "server shutting down"); err == nil && !forcing.Load() {
				closedGracefully.Add(1)
			}
		}(c)
	}
	workers.Wait()
	close(stop)
	watcher.Wait()

	graceful = int(closedGracefully.Load())
	return graceful, len(clients) - graceful
}

func (g *Gateway) BroadcastLocal(channel string, env interface{}) {
	// Routing is handled by the router; left as extension point.
}
