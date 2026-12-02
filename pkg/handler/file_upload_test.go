package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
	"github.com/stretchr/testify/require"
)

func TestUnitFileUploadArguments(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "upload.txt")
	require.NoError(t, os.WriteFile(path, []byte("attachment"), 0600))
	ch := &ConversationsHandler{}
	for _, tt := range []struct {
		name       string
		args       map[string]any
		policy     string
		wantErr    string
		wantBytes  string
		wantThread string
	}{
		{"file in a DM thread", map[string]any{"channel_id": "D123", "file_path": path, "thread_ts": "1234567890.123456", "initial_comment": "Caption"}, "D123", "", "attachment", "1234567890.123456"},
		{"inline text", map[string]any{"channel_id": "C123", "filename": "payload.txt", "content": "text"}, "true", "", "text", ""},
		{"base64", map[string]any{"channel_id": "G123", "filename": "binary", "content_base64": "AAEC"}, "true", "", "\x00\x01\x02", ""},
		{"malformed base64", map[string]any{"channel_id": "C123", "filename": "binary", "content_base64": "!!!"}, "true", "invalid content_base64", "", ""},
		{"wrong thread type", map[string]any{"channel_id": "D123", "file_path": path, "thread_ts": 123.000001}, "", "thread_ts must be a string", "", ""},
		{"wrong thread format", map[string]any{"channel_id": "D123", "file_path": path, "thread_ts": "123.12"}, "", "parent message timestamp", "", ""},
		{"empty thread", map[string]any{"channel_id": "D123", "file_path": path, "thread_ts": ""}, "", "parent message timestamp", "", ""},
		{"denied DM", map[string]any{"channel_id": " D123 ", "file_path": path}, "!D123", "not allowed", "", ""},
		{"DM ID case", map[string]any{"channel_id": "d123", "file_path": path}, "!D123", "conversation ID", "", ""},
		{"missing destination", map[string]any{"file_path": path}, "true", "conversation ID", "", ""},
		{"missing source", map[string]any{"channel_id": "C123"}, "true", "exactly one", "", ""},
		{"multiple sources", map[string]any{"channel_id": "C123", "file_path": path, "content": "x"}, "true", "exactly one", "", ""},
		{"wrong source type", map[string]any{"channel_id": "C123", "file_path": path, "content": 1}, "true", "content must be a string", "", ""},
		{"inline requires filename", map[string]any{"channel_id": "C123", "content": "x"}, "true", "filename is required", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := mcp.CallToolRequest{}
			request.Params.Arguments = tt.args
			called := false
			result, err := ch.runFileUpload(t.Context(), request, tt.policy, []string{dir},
				func(_ context.Context, upload slack.UploadFileParameters) (*slack.FileSummary, error) {
					called = true
					data, err := io.ReadAll(upload.Reader)
					require.NoError(t, err)
					require.Equal(t, tt.wantBytes, string(data))
					require.Equal(t, len(data), upload.FileSize)
					require.Equal(t, tt.wantThread, upload.ThreadTimestamp)
					if comment, ok := tt.args["initial_comment"]; ok {
						require.Equal(t, comment, upload.InitialComment)
					}
					return &slack.FileSummary{ID: "F123", Title: "title\x01"}, nil
				})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.False(t, called)
				return
			}
			require.NoError(t, err)
			require.True(t, called)
			var body map[string]any
			require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcp.TextContent).Text), &body))
			require.Equal(t, "F123", body["file_id"])
			require.Equal(t, "title\x01", body["title"])
		})
	}
}

func TestUnitUploadPaths(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "staging")
	other := filepath.Join(base, "staging-other")
	require.NoError(t, os.Mkdir(root, 0700))
	require.NoError(t, os.Mkdir(other, 0700))
	inside := filepath.Join(root, "regular")
	outside := filepath.Join(other, "regular")
	require.NoError(t, os.WriteFile(inside, []byte("inside"), 0600))
	require.NoError(t, os.WriteFile(outside, []byte("outside"), 0600))
	file, size, err := openUploadFile(inside, []string{root})
	require.NoError(t, err)
	require.Equal(t, len("inside"), size)
	require.NoError(t, file.Close())
	_, _, err = openUploadFile(inside, nil)
	require.ErrorContains(t, err, "SLACK_MCP_FILE_UPLOAD_PATHS")
	_, _, err = openUploadFile(outside, []string{root})
	require.ErrorContains(t, err, "outside")
	_, _, err = openUploadFile(root, []string{root})
	require.ErrorContains(t, err, "not a regular file")
	require.NoError(t, os.Truncate(inside, maxUploadFileSizeBytes+1))
	_, _, err = openUploadFile(inside, []string{root})
	require.ErrorContains(t, err, "file size")

	t.Run("confines ancestor symlinks", func(t *testing.T) {
		alias := filepath.Join(root, "alias")
		if err := os.Symlink(other, alias); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		_, _, err := openUploadFile(filepath.Join(alias, "regular"), []string{root})
		require.Error(t, err)
	})
}

func TestUnitValidateFileUploadConfig(t *testing.T) {
	dir := t.TempDir()
	for _, valid := range []string{"", "true", "1", "D123, C123", " !D123, !C123"} {
		require.NoError(t, ValidateFileUploadConfig(valid, dir))
	}
	for _, invalid := range []string{"!D123,C123", "d123", "!", ",D123", "D123,"} {
		require.Error(t, ValidateFileUploadConfig(invalid, dir))
	}
	require.ErrorContains(t, ValidateFileUploadConfig("true", "relative"), "absolute")
	require.ErrorContains(t, ValidateFileUploadConfig("true", filepath.Join(dir, "missing")), "invalid")
}

func TestUnitFileUploadClosesFileOnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "upload.txt")
	require.NoError(t, os.WriteFile(path, []byte("content"), 0600))
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"channel_id": "D123", "file_path": path}
	var file *os.File
	ch := &ConversationsHandler{}
	_, err := ch.runFileUpload(t.Context(), req, "true", []string{dir},
		func(_ context.Context, upload slack.UploadFileParameters) (*slack.FileSummary, error) {
			file = upload.Reader.(*os.File)
			return nil, errors.New("upload failed")
		})
	require.ErrorContains(t, err, "upload failed")
	require.NotNil(t, file)
	_, err = file.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
}
