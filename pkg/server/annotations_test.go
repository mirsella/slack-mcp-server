package server

import (
	"testing"

	"github.com/korotovsky/slack-mcp-server/pkg/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// mcp-go marks every tool destructive unless told otherwise, so a read-only
// tool must clear that hint explicitly.
func TestUnitReadOnlyToolsAreNotDestructive(t *testing.T) {
	for _, name := range []string{"SLACK_MCP_XOXP_TOKEN", "SLACK_MCP_XOXB_TOKEN"} {
		t.Setenv(name, "")
	}
	t.Setenv("SLACK_MCP_XOXC_TOKEN", "demo")
	t.Setenv("SLACK_MCP_XOXD_TOKEN", "demo")
	s := NewMCPServer(provider.New("stdio", zap.NewNop()), zap.NewNop(), ValidToolNames)

	readOnly := 0
	for name, tool := range s.server.ListTools() {
		hints := tool.Tool.Annotations
		if hints.ReadOnlyHint == nil || !*hints.ReadOnlyHint {
			continue
		}
		readOnly++
		require.NotNil(t, hints.DestructiveHint, name)
		assert.False(t, *hints.DestructiveHint, name)
	}
	assert.Positive(t, readOnly)
}
