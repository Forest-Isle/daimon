package mcp

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Forest-Isle/daimon/internal/store"
	"github.com/Forest-Isle/daimon/internal/world"
	mcpapi "github.com/mark3labs/mcp-go/mcp"
)

func TestMemorySearchHandlerUsesCanonicalWorldAndOwnerScope(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcp-memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	worldStore := world.NewStore(db.DB)
	ctx := context.Background()
	for _, record := range []world.MemoryRecord{
		{ID: "u1-memory", Scope: world.MemoryScopeUser, UserID: "u1", Content: "private launch phrase alpha"},
		{ID: "u2-memory", Scope: world.MemoryScopeUser, UserID: "u2", Content: "private launch phrase beta"},
	} {
		if _, _, err := worldStore.Remember(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	if err := worldStore.AppendJournal(ctx, world.JournalEntry{
		ID: "u1-journal", Kind: "decision", Scope: string(world.MemoryScopeUser),
		UserID: "u1", Summary: "private launch phrase journal detail",
	}); err != nil {
		t.Fatal(err)
	}
	handler := makeMemorySearchHandler(worldStore, world.MemoryOwner{UserID: "u1"})
	result, err := handler(ctx, mcpapi.CallToolRequest{Params: mcpapi.CallToolParams{
		Name:      "daimon_memory_search",
		Arguments: map[string]any{"query": "private launch phrase", "user_id": "u2", "limit": float64(10)},
	}})
	if err != nil || result.IsError || len(result.Content) != 1 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	text, ok := result.Content[0].(mcpapi.TextContent)
	if !ok {
		t.Fatalf("content type=%T", result.Content[0])
	}
	if !strings.Contains(text.Text, "u1-memory") || strings.Contains(text.Text, "u2-memory") || strings.Contains(text.Text, "u1-journal") {
		t.Fatalf("owner scope leaked in MCP result: %s", text.Text)
	}
}

func TestMemorySearchHandlerRejectsWhitespaceQuery(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcp-memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	handler := makeMemorySearchHandler(world.NewStore(db.DB), world.MemoryOwner{})
	result, err := handler(context.Background(), mcpapi.CallToolRequest{Params: mcpapi.CallToolParams{
		Name: "daimon_memory_search", Arguments: map[string]any{"query": " \n\t "},
	}})
	if err != nil || !result.IsError {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}
