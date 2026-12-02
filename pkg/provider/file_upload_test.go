package provider

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type uploadRoundTripper func(*http.Request) (*http.Response, error)

func (fn uploadRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestUnitSlackUploadProtocol(t *testing.T) {
	for _, tt := range []struct {
		name         string
		slotURL      string
		status       int
		conversation string
		complete     string
		wantErr      string
		transferred  bool
		completed    bool
	}{
		{"shares with caption in the thread", "https://files.slack.com/upload/secret", 200, "", `{"ok":true,"files":[{"id":"F123","title":"file"}]}`, "", true, true},
		{"rejects unexpected upload host", "https://example.test/secret", 200, "", "", "invalid file upload URL", false, false},
		{"doesn't share rejected transfer", "https://files.slack.com/upload/secret", 403, "", "", "HTTP 403", true, false},
		{"reports failure at completion", "https://files.slack.com/upload/secret", 200, "", `{"ok":false,"error":"not_in_channel"}`, "check the destination before retrying", true, true},
		{"rejects mismatched confirmation", "https://files.slack.com/upload/secret", 200, "", `{"ok":true,"files":[{"id":"F456"}]}`, "did not confirm file F123", true, true},
		{"rejects a channel before sending bytes", "", 0, `{"ok":true,"channel":{"id":"D123","is_channel":true,"is_member":false}}`, "", "join the Slack channel", false, false},
		{"rejects an inaccessible DM", "", 0, `{"ok":false,"error":"channel_not_found"}`, "", "channel_not_found", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			completed := make(chan struct{}, 1)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, r.ParseForm())
				switch r.URL.Path {
				case "/conversations.info":
					assert.Equal(t, "D123", r.Form.Get("channel"))
					info := tt.conversation
					if info == "" {
						info = `{"ok":true,"channel":{"id":"D123","is_im":true}}`
					}
					fmt.Fprint(w, info)
				case "/files.getUploadURLExternal":
					assert.NotEmpty(t, tt.slotURL, "must check the destination before asking for an upload URL")
					assert.Equal(t, "file.txt", r.Form.Get("filename"))
					assert.Equal(t, "4", r.Form.Get("length"))
					fmt.Fprintf(w, `{"ok":true,"file_id":"F123","upload_url":%q}`, tt.slotURL)
				case "/files.completeUploadExternal":
					completed <- struct{}{}
					assert.Equal(t, "D123", r.Form.Get("channel_id"))
					assert.Equal(t, "a caption", r.Form.Get("initial_comment"))
					assert.Equal(t, "123.000001", r.Form.Get("thread_ts"))
					assert.JSONEq(t, `[{"id":"F123","title":"file"}]`, r.Form.Get("files"))
					fmt.Fprint(w, tt.complete)
				default:
					t.Errorf("unexpected API endpoint: %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer api.Close()
			transferred := false
			c := &MCPSlackClient{
				slackClient: slack.New("fake-token", slack.OptionAPIURL(api.URL+"/")),
				uploadHTTP: &http.Client{Transport: uploadRoundTripper(func(req *http.Request) (*http.Response, error) {
					transferred = true
					assert.Equal(t, http.MethodPost, req.Method)
					assert.Equal(t, int64(4), req.ContentLength)
					assert.Equal(t, "application/octet-stream", req.Header.Get("Content-Type"))
					assert.Empty(t, req.Header.Get("Authorization"))
					assert.Empty(t, req.Header.Get("Cookie"))
					data, err := io.ReadAll(req.Body)
					assert.NoError(t, err)
					assert.Equal(t, "file", string(data))
					req.Body.Close()
					return &http.Response{StatusCode: tt.status, Body: http.NoBody}, nil
				})},
			}
			result, err := c.UploadFileContext(t.Context(), slack.UploadFileParameters{
				Filename: "file.txt", FileSize: 4, Reader: strings.NewReader("file grew"),
				Title: "file", Channel: "D123", ThreadTimestamp: "123.000001", InitialComment: "a caption",
			})
			if tt.wantErr == "" {
				require.NoError(t, err)
				require.Equal(t, "F123", result.ID)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
				if tt.slotURL != "" {
					require.NotContains(t, err.Error(), tt.slotURL)
				}
			}
			require.Equal(t, tt.transferred, transferred)
			require.Equal(t, tt.completed, len(completed) == 1)
		})
	}
}

func TestUnitSlackUploadHidesSignedURLInNetworkError(t *testing.T) {
	const signedURL = "https://files.slack.com/upload/private"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/conversations.info" {
			fmt.Fprint(w, `{"ok":true,"channel":{"id":"D123","is_im":true}}`)
			return
		}
		assert.Equal(t, "/files.getUploadURLExternal", r.URL.Path)
		fmt.Fprintf(w, `{"ok":true,"file_id":"F123","upload_url":%q}`, signedURL)
	}))
	defer api.Close()
	c := &MCPSlackClient{
		slackClient: slack.New("fake-token", slack.OptionAPIURL(api.URL+"/")),
		uploadHTTP: &http.Client{Transport: uploadRoundTripper(func(req *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: req.URL.String(), Err: io.ErrUnexpectedEOF}
		})},
	}
	_, err := c.UploadFileContext(t.Context(), slack.UploadFileParameters{
		Channel: "D123", Filename: "file.txt", FileSize: 4, Reader: strings.NewReader("file"),
	})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NotContains(t, err.Error(), signedURL)
}
