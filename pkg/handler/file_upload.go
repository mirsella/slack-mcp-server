package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/slack-go/slack"
)

const maxUploadFileSizeBytes = 100 * 1024 * 1024

var uploadConversationID = regexp.MustCompile(`^[CDG][A-Z0-9]+$`)
var uploadThreadTimestamp = regexp.MustCompile(`^[0-9]+\.[0-9]{6}$`)

func ValidateFileUploadConfig(policy, paths string) error {
	if policy != "" && policy != "true" && policy != "1" {
		deny := strings.HasPrefix(strings.TrimSpace(policy), "!")
		for _, item := range strings.Split(policy, ",") {
			item = strings.TrimSpace(item)
			if deny != strings.HasPrefix(item, "!") || !uploadConversationID.MatchString(strings.TrimPrefix(item, "!")) {
				return errors.New("SLACK_MCP_FILE_UPLOAD_TOOL must be true, 1, or a list of Slack conversation IDs that are either all allowed or all !excluded")
			}
		}
	}
	for _, path := range uploadRoots(paths) {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("SLACK_MCP_FILE_UPLOAD_PATHS entry %q must be an absolute directory", path)
		}
		root, err := os.OpenRoot(path)
		if err != nil {
			return fmt.Errorf("invalid SLACK_MCP_FILE_UPLOAD_PATHS directory: %w", err)
		}
		root.Close()
	}
	return nil
}

func uploadRoots(paths string) []string {
	var roots []string
	for _, path := range strings.Split(paths, ",") {
		if path = strings.TrimSpace(path); path != "" {
			roots = append(roots, path)
		}
	}
	return roots
}

func openUploadFile(path string, roots []string) (*os.File, int, error) {
	if len(roots) == 0 {
		return nil, 0, errors.New("file_path requires SLACK_MCP_FILE_UPLOAD_PATHS")
	}
	if !filepath.IsAbs(path) {
		return nil, 0, errors.New("file_path must be absolute")
	}

	var openErr error
	for _, dir := range roots {
		relative, err := filepath.Rel(dir, path)
		if err != nil || !filepath.IsLocal(relative) {
			continue
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			openErr = err
			continue
		}
		// Root resolves symlinks and opens the file in one confined operation.
		file, err := root.OpenFile(relative, os.O_RDONLY|openUploadExtraFlags, 0)
		root.Close()
		if err != nil {
			openErr = err
			continue
		}
		info, err := file.Stat()
		if err == nil && info.Mode().IsRegular() {
			if size := info.Size(); size > 0 && size <= maxUploadFileSizeBytes {
				return file, int(size), nil
			}
			err = fmt.Errorf("file size %d must be between 1 and %d bytes", info.Size(), maxUploadFileSizeBytes)
		} else if err == nil {
			err = errors.New("not a regular file")
		}
		file.Close()
		return nil, 0, err
	}
	if openErr != nil {
		return nil, 0, fmt.Errorf("cannot open file_path inside SLACK_MCP_FILE_UPLOAD_PATHS: %w", openErr)
	}
	return nil, 0, errors.New("file_path is outside SLACK_MCP_FILE_UPLOAD_PATHS")
}

func uploadContent(path, text, encoded string, roots []string) (io.Reader, int, error) {
	if path != "" {
		file, size, err := openUploadFile(path, roots)
		if err != nil {
			return nil, 0, err
		}
		return file, size, nil
	}
	if encoded != "" {
		if len(encoded) > base64.StdEncoding.EncodedLen(maxUploadFileSizeBytes) {
			return nil, 0, errors.New("content_base64 exceeds the upload limit; use unwrapped base64")
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, 0, fmt.Errorf("invalid content_base64: %w", err)
		}
		if len(decoded) == 0 || len(decoded) > maxUploadFileSizeBytes {
			return nil, 0, fmt.Errorf("decoded content must be between 1 and %d bytes", maxUploadFileSizeBytes)
		}
		return bytes.NewReader(decoded), len(decoded), nil
	}
	if len(text) > maxUploadFileSizeBytes {
		return nil, 0, fmt.Errorf("content exceeds %d bytes", maxUploadFileSizeBytes)
	}
	return strings.NewReader(text), len(text), nil
}

func (ch *ConversationsHandler) parseFileUpload(ctx context.Context, request mcp.CallToolRequest, policy string, roots []string) (slack.UploadFileParameters, error) {
	var upload slack.UploadFileParameters
	args := request.GetArguments()
	for _, key := range []string{"channel_id", "thread_ts", "file_path", "content", "content_base64", "filename", "title", "initial_comment", "alt_txt", "snippet_type"} {
		if value, present := args[key]; present {
			if _, ok := value.(string); !ok {
				return upload, fmt.Errorf("%s must be a string", key)
			}
		}
	}
	upload.ThreadTimestamp = request.GetString("thread_ts", "")
	if _, present := args["thread_ts"]; present && !uploadThreadTimestamp.MatchString(upload.ThreadTimestamp) {
		return upload, errors.New("thread_ts must be the parent message timestamp, e.g. 1234567890.123456")
	}
	channel := strings.TrimSpace(request.GetString("channel_id", ""))
	channel, err := ch.resolveChannelID(ctx, channel)
	if err != nil {
		return upload, err
	}
	if !uploadConversationID.MatchString(channel) {
		return upload, errors.New("channel_id must resolve to a Slack conversation ID")
	}
	if !isChannelAllowedForConfig(channel, policy) {
		return upload, fmt.Errorf("file_upload is not allowed in conversation %s", channel)
	}

	path := request.GetString("file_path", "")
	text := request.GetString("content", "")
	encoded := strings.TrimSpace(request.GetString("content_base64", ""))
	sources := 0
	for _, value := range []string{path, text, encoded} {
		if value != "" {
			sources++
		}
	}
	if sources != 1 {
		return upload, errors.New("provide exactly one of file_path, content or content_base64")
	}
	filename := strings.TrimSpace(request.GetString("filename", ""))
	if filename == "" {
		if path == "" {
			return upload, errors.New("filename is required for inline content")
		}
		filename = path
	}
	// Treat either OS path separator as such, including in a caller-supplied filename.
	if strings.ContainsRune(filename, 0) {
		return upload, errors.New("filename must not contain NUL")
	}
	basename := filename[strings.LastIndexAny(filename, `/\`)+1:]
	if basename == "" || basename == "." || basename == ".." {
		return upload, errors.New("filename must name a file")
	}

	upload.Reader, upload.FileSize, err = uploadContent(path, text, encoded, roots)
	if err != nil {
		return upload, err
	}
	upload.Channel = channel
	upload.Filename = basename
	upload.Title = request.GetString("title", basename)
	if upload.Title == "" {
		upload.Title = basename
	}
	upload.InitialComment = request.GetString("initial_comment", "")
	upload.AltTxt = request.GetString("alt_txt", "")
	upload.SnippetType = request.GetString("snippet_type", "")
	return upload, nil
}

// FileUploadHandler constructs the opt-in upload handler with its destination and path policy.
func (ch *ConversationsHandler) FileUploadHandler(policy, paths string) func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	roots := uploadRoots(paths)
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if ready, err := ch.apiProvider.IsReady(); !ready {
			return nil, err
		}
		return ch.runFileUpload(ctx, request, policy, roots, ch.apiProvider.Slack().UploadFileContext)
	}
}

func (ch *ConversationsHandler) runFileUpload(ctx context.Context, request mcp.CallToolRequest, policy string, roots []string, send func(context.Context, slack.UploadFileParameters) (*slack.FileSummary, error)) (*mcp.CallToolResult, error) {
	upload, err := ch.parseFileUpload(ctx, request, policy, roots)
	if err != nil {
		return nil, err
	}
	if file, ok := upload.Reader.(*os.File); ok {
		defer file.Close()
	}
	summary, err := send(ctx, upload)
	if err != nil {
		return nil, err
	}
	result := struct {
		FileID   string `json:"file_id"`
		Filename string `json:"filename"`
		Title    string `json:"title"`
		Size     int    `json:"size"`
		Channel  string `json:"channel"`
		ThreadTS string `json:"thread_ts"`
	}{summary.ID, upload.Filename, summary.Title, upload.FileSize, upload.Channel, upload.ThreadTimestamp}
	data, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return mcp.NewToolResultText(string(data)), nil
}
