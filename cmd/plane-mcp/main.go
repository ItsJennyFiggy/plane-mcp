package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ItsJennyFiggy/plane-mcp/internal/config"
	"github.com/ItsJennyFiggy/plane-mcp/internal/plane"
	"github.com/ItsJennyFiggy/plane-mcp/internal/tools"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// maxHTTPBodyBytes bounds incoming MCP JSON-RPC payloads to 4 MiB to prevent
	// memory exhaustion from oversized requests.
	maxHTTPBodyBytes = 4 << 20
	// authLogInterval limits unauthorized-attempt log lines to once per window
	// to prevent log-volume DoS on unauthenticated traffic.
	authLogInterval = 10 * time.Second
)

type PingArgs struct{}

func createServer() (*mcp.Server, *config.Config, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, fmt.Errorf("config error: %w", err)
	}

	planeClient := plane.NewClient(cfg)
	resolver := plane.NewResolver(planeClient)

	server := mcp.NewServer(&mcp.Implementation{
		Name:    "plane-mcp",
		Version: "1.0.0",
	}, nil)

	// Add ping stub tool
	mcp.AddTool(server, &mcp.Tool{
		Name:        "ping",
		Description: "Verify the MCP server connection",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args PingArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{
					Text: fmt.Sprintf("pong: connected to workspace %s", cfg.PlaneWorkspaceSlug),
				},
			},
		}, nil, nil
	})

	tools.Register(server, planeClient, resolver, cfg)

	return server, cfg, nil
}

// authorizeRequest checks the caller secret from either the Authorization
// Bearer header or the X-Caller-Secret header using constant-time comparison,
// never a URL query param.
func authorizeRequest(req *http.Request, secret string) bool {
	if secret == "" {
		return false
	}
	provided := ""
	auth := req.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		provided = auth[len("Bearer "):]
	}
	if provided == "" {
		provided = req.Header.Get("X-Caller-Secret")
	}
	if len(provided) != len(secret) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(secret)) == 1
}

type authLogThrottler struct {
	mu         sync.Mutex
	interval   time.Duration
	now        func() time.Time
	emit       func(string)
	lastLogged time.Time
	suppressed int
}

func newAuthLogThrottler(interval time.Duration, now func() time.Time, emit func(string)) *authLogThrottler {
	return &authLogThrottler{
		interval: interval,
		now:      now,
		emit:     emit,
	}
}

func (t *authLogThrottler) LogUnauthorized(remoteAddr string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.now()
	if !t.lastLogged.IsZero() && now.Sub(t.lastLogged) < t.interval {
		t.suppressed++
		return
	}

	msg := fmt.Sprintf("Unauthorized connection attempt from %s", remoteAddr)
	if t.suppressed > 0 {
		msg = fmt.Sprintf("%s (suppressed %d prior attempts)", msg, t.suppressed)
		t.suppressed = 0
	}
	t.lastLogged = now
	t.emit(msg)
}

func extractHostAndPort(hostHeader string) (string, string) {
	host := hostHeader
	port := ""
	if idx := strings.LastIndex(hostHeader, ":"); idx != -1 {
		if !strings.HasSuffix(hostHeader, "]") { // Avoid splitting bracketed IPv6 without port
			host = hostHeader[:idx]
			port = hostHeader[idx:]
		}
	}
	return strings.ToLower(strings.TrimSpace(host)), port
}

// createHTTPHandler wraps the stateless MCP Streamable HTTP handler with:
//   - an unauthenticated /healthz readiness endpoint,
//   - a DNS-rebinding-safe Host allowlist rewrite (host.docker.internal + MCP_ALLOWED_HOSTS),
//   - constant-time caller-secret HTTP middleware returning 401 + WWW-Authenticate, and
//   - a 4 MiB request body cap via http.MaxBytesHandler.
func createHTTPHandler(server *mcp.Server, secret string, allowedHosts []string) http.Handler {
	mcpHandler := mcp.NewStreamableHTTPHandler(func(req *http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
	})

	allowedSet := make(map[string]struct{}, len(allowedHosts)+1)
	allowedSet["host.docker.internal"] = struct{}{}
	for _, h := range allowedHosts {
		if trimmed := strings.ToLower(strings.TrimSpace(h)); trimmed != "" {
			allowedSet[trimmed] = struct{}{}
		}
	}

	throttler := newAuthLogThrottler(authLogInterval, time.Now, func(msg string) {
		log.Print(msg)
	})

	protected := http.MaxBytesHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !authorizeRequest(r, secret) {
			throttler.LogUnauthorized(r.RemoteAddr)
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		if r.ContentLength > maxHTTPBodyBytes {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}

		// Normalize explicitly allowlisted Hosts to localhost so go-sdk's loopback
		// DNS-rebinding check accepts Docker/LAN/tunnel ingress while still rejecting
		// arbitrary or spoofed Host headers with 403 Forbidden.
		host, port := extractHostAndPort(r.Host)
		if _, ok := allowedSet[host]; ok {
			r.Host = "localhost" + port
		}

		mcpHandler.ServeHTTP(w, r)
	}), maxHTTPBodyBytes)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte("ok\n"))
			}
			return
		}
		protected.ServeHTTP(w, r)
	})
}

func main() {
	var portFlag string
	var hostFlag string

	flag.StringVar(&portFlag, "port", "", "Port to run the Streamable HTTP server on (e.g. 8080). Overrides PORT env var. If unset, runs stdio transport.")
	flag.StringVar(&hostFlag, "host", "127.0.0.1", "Host/IP address to bind the HTTP server to (default 127.0.0.1). Use 0.0.0.0 to allow connections from Docker containers.")
	flag.Parse()

	port := portFlag
	if port == "" {
		port = os.Getenv("PORT")
	}

	server, cfg, err := createServer()
	if err != nil {
		log.Fatalf("Server startup failed: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if port != "" {
		if cfg.MCPCallerSecret == "" {
			log.Fatal("MCP_CALLER_SECRET must be set to run the Streamable HTTP transport")
		}

		handler := createHTTPHandler(server, cfg.MCPCallerSecret, cfg.MCPAllowedHosts)
		httpServer := &http.Server{
			Addr:              hostFlag + ":" + port,
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			// WriteTimeout must remain 0 so long-lived Streamable HTTP SSE streams
			// and bounded downstream 429 retry chains (up to ~20s) are not severed.
			WriteTimeout:   0,
			IdleTimeout:    120 * time.Second,
			MaxHeaderBytes: 16 << 10,
		}

		go func() {
			log.Printf("Starting plane-mcp Streamable HTTP server on http://%s:%s...", hostFlag, port)
			if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("HTTP server failed: %v", err)
			}
		}()

		<-ctx.Done()
		log.Println("Shutting down Streamable HTTP server...")

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("HTTP server shutdown error: %v", err)
		}
		log.Println("Server exited properly")
		return
	}

	log.Println("Starting plane-mcp server on stdio transport...")
	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil {
		if errors.Is(err, mcp.ErrConnectionClosed) || errors.Is(err, context.Canceled) {
			log.Println("Server stopped")
			return
		}
		log.Fatalf("Server run failed: %v", err)
	}
	log.Println("Server stopped")
}
