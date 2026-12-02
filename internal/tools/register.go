package tools

import (
	"log"

	"github.com/ItsJennyFiggy/plane-mcp/internal/config"
	"github.com/ItsJennyFiggy/plane-mcp/internal/plane"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Register wires up all tool handlers to the MCP server, gated by profile/tool allowlist.
//
// Compile-time interface assertions ensure that *plane.Client and *plane.Resolver satisfy
// the planeClient and planeResolver interfaces defined in tools.go.
func Register(server *mcp.Server, client *plane.Client, resolver *plane.Resolver, cfg *config.Config) {
	// Compile-time interface satisfaction checks.
	var _ planeClient = client
	var _ planeResolver = resolver

	ValidateToolAllowlist(cfg, log.Printf)
	f := &resolverFormatter{resolver: resolver}
	registerWithDeps(server, client, resolver, f, cfg)
}
