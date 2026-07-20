package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/Forest-Isle/daimon/internal/skill"
	"github.com/Forest-Isle/daimon/internal/world"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// ServerDeps holds optional dependencies that MCP server tools use.
// Nil fields disable the corresponding tool.
type ServerDeps struct {
	WorldStore  *world.Store
	MemoryOwner world.MemoryOwner
	SkillMgr    *skill.Manager
}

// RegisterDefaultTools registers all built-in Daimon tools on the server.
// Tools with nil dependencies are silently skipped.
func RegisterDefaultTools(srv *Server, deps ServerDeps) {
	if deps.WorldStore != nil {
		srv.RegisterTool(
			mcp.NewTool("daimon_memory_search",
				mcp.WithDescription("Search Daimon's memory store for relevant entries"),
				mcp.WithString("query", mcp.Description("Search query text"), mcp.Required()),
				mcp.WithNumber("limit", mcp.Description("Maximum number of results (default 5)")),
			),
			makeMemorySearchHandler(deps.WorldStore, deps.MemoryOwner),
		)
		slog.Info("mcp server: registered daimon_memory_search")
	}

	if deps.SkillMgr != nil {
		srv.RegisterTool(
			mcp.NewTool("daimon_skill_list",
				mcp.WithDescription("List all available Daimon skills"),
			),
			makeSkillListHandler(deps.SkillMgr),
		)
		slog.Info("mcp server: registered daimon_skill_list")
	}
}

// makeMemorySearchHandler returns a tool handler that searches the memory store.
func makeMemorySearchHandler(store *world.Store, owner world.MemoryOwner) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ctx = world.WithPrincipal(ctx, owner)
		args := req.GetArguments()
		query, _ := args["query"].(string)
		query = strings.TrimSpace(query)
		if query == "" {
			return mcp.NewToolResultError("query parameter is required"), nil
		}

		limit := 5
		if l, ok := args["limit"].(float64); ok && l > 0 {
			limit = int(l)
		}
		if limit > 100 {
			limit = 100
		}

		results, err := store.Retrieve(ctx, world.Query{
			Text: query, Kinds: canonicalMemoryKinds(), Limit: limit,
			UserID: owner.UserID, SessionID: owner.SessionID,
		})
		if err != nil && len(results) == 0 {
			return mcp.NewToolResultError(fmt.Sprintf("memory search failed: %v", err)), nil
		}

		if len(results) == 0 {
			return mcp.NewToolResultText("No matching memories found."), nil
		}

		type resultEntry struct {
			ID      string  `json:"id"`
			Source  string  `json:"source"`
			Kind    string  `json:"kind,omitempty"`
			Title   string  `json:"title,omitempty"`
			Content string  `json:"content,omitempty"`
			Score   float64 `json:"score"`
		}
		entries := make([]resultEntry, len(results))
		for i, r := range results {
			entries[i] = resultEntry{ID: r.ID, Source: r.Source, Kind: r.Kind,
				Title: r.Title, Content: r.Text, Score: r.Score}
		}
		data, _ := json.Marshal(entries)
		return mcp.NewToolResultText(string(data)), nil
	}
}

func canonicalMemoryKinds() []string {
	return []string{"semantic", "episodic", "procedural", "profile", "autobiographical"}
}

// makeSkillListHandler returns a tool handler that lists available skills.
func makeSkillListHandler(mgr *skill.Manager) mcpserver.ToolHandlerFunc {
	return func(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		skills := mgr.All()
		if len(skills) == 0 {
			return mcp.NewToolResultText("No skills available."), nil
		}

		type skillEntry struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Version     string `json:"version,omitempty"`
		}
		entries := make([]skillEntry, len(skills))
		for i, s := range skills {
			entries[i] = skillEntry{
				Name:        s.Name,
				Description: s.Description,
				Version:     s.Version,
			}
		}
		data, _ := json.Marshal(entries)
		return mcp.NewToolResultText(string(data)), nil
	}
}
