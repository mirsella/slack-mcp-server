package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/slack-go/slack"
)

func (c *MCPSlackClient) UploadFileContext(ctx context.Context, params slack.UploadFileParameters) (*slack.FileSummary, error) {
	channel, err := c.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: params.Channel})
	if err != nil {
		return nil, fmt.Errorf("check Slack upload destination: %w", err)
	}
	if channel.ID != params.Channel || channel.IsArchived {
		return nil, errors.New("Slack upload destination is missing or archived")
	}
	if channel.IsChannel && !channel.IsPrivate && !channel.IsMember {
		return nil, errors.New("join the Slack channel before uploading a file")
	}

	ticket, err := c.slackClient.GetUploadURLExternalContext(ctx, slack.GetUploadURLExternalParameters{
		FileName:    params.Filename,
		FileSize:    params.FileSize,
		AltTxt:      params.AltTxt,
		SnippetType: params.SnippetType,
	})
	if err != nil {
		return nil, fmt.Errorf("request Slack upload slot: %w", err)
	}
	if ticket.FileID == "" {
		return nil, errors.New("Slack returned an upload slot without a file ID")
	}
	destination, err := url.Parse(ticket.UploadURL)
	if err != nil || destination.Scheme != "https" || destination.User != nil ||
		(destination.Host != "files.slack.com" && destination.Host != "files.slack-gov.com") {
		return nil, errors.New("Slack returned an invalid file upload URL")
	}

	// Slack accepts a raw body. The signed URL needs neither a token nor cookies,
	// and streaming it directly avoids slack-go's multipart pipe goroutine.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, destination.String(),
		io.LimitReader(params.Reader, int64(params.FileSize)))
	if err != nil {
		return nil, errors.New("cannot create Slack file upload request")
	}
	req.ContentLength = int64(params.FileSize)
	req.Header.Set("Content-Type", "application/octet-stream")
	response, err := c.uploadHTTP.Do(req)
	if err != nil {
		// net/http includes the signed URL in *url.Error.
		var requestErr *url.Error
		for errors.As(err, &requestErr) {
			err = requestErr.Err
		}
		return nil, fmt.Errorf("transfer file to Slack: %w", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("transfer file to Slack: HTTP %d", response.StatusCode)
	}

	shared, err := c.slackClient.CompleteUploadExternalContext(ctx, slack.CompleteUploadExternalParameters{
		Files:           []slack.FileSummary{{ID: ticket.FileID, Title: params.Title}},
		Channel:         params.Channel,
		InitialComment:  params.InitialComment,
		ThreadTimestamp: params.ThreadTimestamp,
	})
	if err != nil {
		return nil, fmt.Errorf("could not confirm Slack shared file %s; check the destination before retrying: %w", ticket.FileID, err)
	}
	if len(shared.Files) != 1 || shared.Files[0].ID != ticket.FileID {
		return nil, fmt.Errorf("Slack did not confirm file %s; check the destination before retrying", ticket.FileID)
	}
	return &shared.Files[0], nil
}
