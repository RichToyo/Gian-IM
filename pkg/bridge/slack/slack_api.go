package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxAttachmentDownloadBytes = 50 << 20 // 50 MiB

// SlackChannel describes a Slack channel returned by conversations.list / conversations.create.
type SlackChannel struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsPrivate bool   `json:"is_private"`
	IsMember  bool   `json:"is_member"`
}

// PostMessageRequest describes a chat.postMessage payload.
type PostMessageRequest struct {
	Channel        string
	Text           string
	Blocks         []MarkdownBlock
	ThreadTS       string
	ReplyBroadcast bool
	Username       string
	IconURL        string
	IconEmoji      string
	UseUserToken   bool
}

// UpdateMessageRequest describes a chat.update payload.
type UpdateMessageRequest struct {
	Channel      string
	TS           string
	Text         string
	Blocks       []MarkdownBlock
	UseUserToken bool
}

// DeleteMessageRequest describes a chat.delete payload.
type DeleteMessageRequest struct {
	Channel      string
	TS           string
	UseUserToken bool
}

// SlackAPIError represents an ok=false response from Slack Web API.
type SlackAPIError struct {
	Method string
	Code   string
}

func (e *SlackAPIError) Error() string {
	return fmt.Sprintf("slack api %s failed: %s", e.Method, e.Code)
}

// SlackClient wraps Slack Web API + Socket Mode connection bootstrap.
type SlackClient struct {
	apiBase   string
	botToken  string
	appToken  string
	userToken string
	http      *http.Client
}

// NewSlackClient creates a Slack Web API client.
func NewSlackClient(apiBase, botToken, appToken, userToken string, httpClient *http.Client) *SlackClient {
	apiBase = strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if apiBase == "" {
		apiBase = DefaultSlackAPIBaseURL
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &SlackClient{
		apiBase:   apiBase,
		botToken:  strings.TrimSpace(botToken),
		appToken:  strings.TrimSpace(appToken),
		userToken: strings.TrimSpace(userToken),
		http:      httpClient,
	}
}

func (c *SlackClient) HasUserToken() bool {
	return c.userToken != ""
}

func (c *SlackClient) tokenFor(useUser bool) string {
	if useUser && c.userToken != "" {
		return c.userToken
	}
	return c.botToken
}

func (c *SlackClient) callJSON(ctx context.Context, method, token string, reqBody any, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/"+method, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	return c.doSlackAPI(req, method, respOut)
}

func (c *SlackClient) callForm(ctx context.Context, method, token string, form url.Values, respOut any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/"+method, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return c.doSlackAPI(req, method, respOut)
}

func (c *SlackClient) callGet(ctx context.Context, method, token string, q url.Values, respOut any) error {
	endpoint := c.apiBase + "/" + method
	if len(q) > 0 {
		endpoint += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return c.doSlackAPI(req, method, respOut)
}

func (c *SlackClient) doSlackAPI(req *http.Request, method string, respOut any) error {
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("slack api %s transport error: %w", method, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("slack api %s read error: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("slack api %s HTTP %d", method, resp.StatusCode)
	}
	var env struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("slack api %s decode error: %w", method, err)
	}
	if !env.OK {
		return &SlackAPIError{Method: method, Code: env.Error}
	}
	if respOut != nil {
		if err := json.Unmarshal(raw, respOut); err != nil {
			return fmt.Errorf("slack api %s payload decode error: %w", method, err)
		}
	}
	return nil
}

// SlackAuthTest describes the response from Slack's auth.test Web API.
type SlackAuthTest struct {
	URL    string `json:"url"`
	Team   string `json:"team"`
	User   string `json:"user"`
	TeamID string `json:"team_id"`
	UserID string `json:"user_id"`
	BotID  string `json:"bot_id"`
}

// AuthTest calls auth.test using the bot token to resolve the bot's user_id and bot_id.
func (c *SlackClient) AuthTest(ctx context.Context) (SlackAuthTest, error) {
	if c.botToken == "" {
		return SlackAuthTest{}, errors.New("slack bot token is required for auth.test")
	}
	var out SlackAuthTest
	if err := c.callJSON(ctx, "auth.test", c.botToken, nil, &out); err != nil {
		return SlackAuthTest{}, err
	}
	return out, nil
}

// OpenDMConversation opens or retrieves the native 1:1 DM channel (D...) between this bot and userID.
func (c *SlackClient) OpenDMConversation(ctx context.Context, userID string) (string, error) {
	if c.botToken == "" {
		return "", errors.New("slack bot token is required for conversations.open")
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", errors.New("userID is required for conversations.open")
	}
	var out struct {
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if err := c.callJSON(ctx, "conversations.open", c.botToken, map[string]any{
		"users": userID,
	}, &out); err != nil {
		return "", err
	}
	id := strings.TrimSpace(out.Channel.ID)
	if id == "" {
		return "", errors.New("slack conversations.open returned empty channel id")
	}
	return id, nil
}

// OpenSocketModeConnection calls apps.connections.open with SLACK_APP_TOKEN and returns the WSS URL.
func (c *SlackClient) OpenSocketModeConnection(ctx context.Context) (string, error) {
	if c.appToken == "" {
		return "", errors.New("SLACK_APP_TOKEN is required for Socket Mode")
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := c.callJSON(ctx, "apps.connections.open", c.appToken, nil, &out); err != nil {
		return "", err
	}
	if strings.TrimSpace(out.URL) == "" {
		return "", errors.New("slack apps.connections.open returned empty url")
	}
	return out.URL, nil
}

// ListConversations lists accessible public and private Slack channels with cursor pagination.
func (c *SlackClient) ListConversations(ctx context.Context) ([]SlackChannel, error) {
	var all []SlackChannel
	cursor := ""
	for {
		q := url.Values{
			"types":            {"public_channel,private_channel"},
			"exclude_archived": {"true"},
			"limit":            {"200"},
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var out struct {
			Channels         []SlackChannel `json:"channels"`
			ResponseMetadata struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if err := c.callGet(ctx, "conversations.list", c.botToken, q, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Channels...)
		cursor = strings.TrimSpace(out.ResponseMetadata.NextCursor)
		if cursor == "" {
			break
		}
	}
	return all, nil
}

// CreateConversation creates a public or private Slack channel.
func (c *SlackClient) CreateConversation(ctx context.Context, name string, isPrivate bool) (SlackChannel, error) {
	var out struct {
		Channel SlackChannel `json:"channel"`
	}
	err := c.callJSON(ctx, "conversations.create", c.botToken, map[string]any{
		"name":       name,
		"is_private": isPrivate,
	}, &out)
	if err != nil {
		return SlackChannel{}, err
	}
	return out.Channel, nil
}

// InviteToConversation invites a Slack user into a channel, ignoring already_in_channel.
func (c *SlackClient) InviteToConversation(ctx context.Context, channelID, userID string) error {
	err := c.callJSON(ctx, "conversations.invite", c.botToken, map[string]any{
		"channel": channelID,
		"users":   userID,
	}, nil)
	var apiErr *SlackAPIError
	if errors.As(err, &apiErr) && (apiErr.Code == "already_in_channel" || apiErr.Code == "cant_invite_self") {
		return nil
	}
	return err
}

// PostMessage calls chat.postMessage and returns the created Slack message ts and token kind used.
// It sends both Block Kit markdown blocks and a mrkdwn-formatted text fallback, automatically
// retrying once without blocks if Slack rejects the blocks payload.
func (c *SlackClient) PostMessage(ctx context.Context, req PostMessageRequest) (string, string, error) {
	useUser := req.UseUserToken && c.userToken != ""
	tokenKind := TokenKindBot
	if useUser {
		tokenKind = TokenKindUser
	}

	mrkdwnText := MarkdownToSlackMrkdwn(req.Text)
	blocks := req.Blocks
	if len(blocks) == 0 && strings.TrimSpace(req.Text) != "" {
		blocks = BuildSlackMarkdownBlocks(req.Text)
	}

	payload := map[string]any{
		"channel": req.Channel,
		"text":    mrkdwnText,
	}
	if len(blocks) > 0 {
		payload["blocks"] = blocks
	}
	if req.ThreadTS != "" {
		payload["thread_ts"] = req.ThreadTS
		if req.ReplyBroadcast {
			payload["reply_broadcast"] = true
		}
	}
	if !useUser {
		if req.Username != "" {
			payload["username"] = req.Username
		}
		if req.IconURL != "" {
			payload["icon_url"] = req.IconURL
		} else if req.IconEmoji != "" {
			payload["icon_emoji"] = req.IconEmoji
		}
	}

	var out struct {
		TS string `json:"ts"`
	}
	err := c.callJSON(ctx, "chat.postMessage", c.tokenFor(useUser), payload, &out)
	if err != nil && len(blocks) > 0 && shouldFallbackWithoutBlocks(err, useUser) {
		delete(payload, "blocks")
		out.TS = ""
		err = c.callJSON(ctx, "chat.postMessage", c.tokenFor(useUser), payload, &out)
	}
	if err != nil {
		return "", tokenKind, err
	}
	if out.TS == "" {
		return "", tokenKind, errors.New("slack chat.postMessage returned empty ts")
	}
	return out.TS, tokenKind, nil
}

// UpdateMessage calls chat.update with both Block Kit markdown blocks and a mrkdwn fallback,
// automatically retrying once without blocks if Slack rejects the blocks payload.
func (c *SlackClient) UpdateMessage(ctx context.Context, req UpdateMessageRequest) error {
	useUser := req.UseUserToken && c.userToken != ""
	mrkdwnText := MarkdownToSlackMrkdwn(req.Text)
	blocks := req.Blocks
	if len(blocks) == 0 && strings.TrimSpace(req.Text) != "" {
		blocks = BuildSlackMarkdownBlocks(req.Text)
	}

	payload := map[string]any{
		"channel": req.Channel,
		"ts":      req.TS,
		"text":    mrkdwnText,
	}
	if len(blocks) > 0 {
		payload["blocks"] = blocks
	}
	err := c.callJSON(ctx, "chat.update", c.tokenFor(useUser), payload, nil)
	if err != nil && len(blocks) > 0 && shouldFallbackWithoutBlocks(err, useUser) {
		delete(payload, "blocks")
		err = c.callJSON(ctx, "chat.update", c.tokenFor(useUser), payload, nil)
	}
	return err
}

func shouldFallbackWithoutBlocks(err error, useUser bool) bool {
	var apiErr *SlackAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.Code {
	case "invalid_blocks", "invalid_blocks_format", "msg_too_long":
		return true
	}
	if strings.Contains(apiErr.Code, "block") {
		return true
	}
	if useUser && (apiErr.Code == "invalid_arguments" || apiErr.Code == "not_allowed_token_type") {
		return true
	}
	return false
}

// DeleteMessage calls chat.delete, ignoring message_not_found.
func (c *SlackClient) DeleteMessage(ctx context.Context, req DeleteMessageRequest) error {
	useUser := req.UseUserToken && c.userToken != ""
	err := c.callJSON(ctx, "chat.delete", c.tokenFor(useUser), map[string]any{
		"channel": req.Channel,
		"ts":      req.TS,
	}, nil)
	var apiErr *SlackAPIError
	if errors.As(err, &apiErr) && apiErr.Code == "message_not_found" {
		return nil
	}
	return err
}

// AddReaction calls reactions.add, ignoring already_reacted.
func (c *SlackClient) AddReaction(ctx context.Context, channel, ts, name string, useUserToken bool) error {
	useUser := useUserToken && c.userToken != ""
	err := c.callJSON(ctx, "reactions.add", c.tokenFor(useUser), map[string]any{
		"channel":   channel,
		"timestamp": ts,
		"name":      name,
	}, nil)
	var apiErr *SlackAPIError
	if errors.As(err, &apiErr) && apiErr.Code == "already_reacted" {
		return nil
	}
	return err
}

// RemoveReaction calls reactions.remove, ignoring no_reaction.
func (c *SlackClient) RemoveReaction(ctx context.Context, channel, ts, name string, useUserToken bool) error {
	useUser := useUserToken && c.userToken != ""
	err := c.callJSON(ctx, "reactions.remove", c.tokenFor(useUser), map[string]any{
		"channel":   channel,
		"timestamp": ts,
		"name":      name,
	}, nil)
	var apiErr *SlackAPIError
	if errors.As(err, &apiErr) && apiErr.Code == "no_reaction" {
		return nil
	}
	return err
}

// SetAssistantThreadStatus calls Slack's assistant.threads.setStatus Web API using the bot token.
// Passing an empty status clears the native AI Assistant status bar.
func (c *SlackClient) SetAssistantThreadStatus(ctx context.Context, channelID, threadTS, status string, loadingMessages []string) error {
	if c.botToken == "" {
		return errors.New("slack bot token is required for assistant.threads.setStatus")
	}
	channelID = strings.TrimSpace(channelID)
	threadTS = strings.TrimSpace(threadTS)
	if channelID == "" || threadTS == "" {
		return errors.New("channel_id and thread_ts are required for assistant.threads.setStatus")
	}
	payload := map[string]any{
		"channel_id": channelID,
		"thread_ts":  threadTS,
		"status":     status,
	}
	if status != "" && len(loadingMessages) > 0 {
		payload["loading_messages"] = loadingMessages
	}
	return c.callJSON(ctx, "assistant.threads.setStatus", c.botToken, payload, nil)
}

// UploadFile uploads a file to Slack via Slack's v2 external upload flow:
// files.getUploadURLExternal -> POST upload_url -> files.completeUploadExternal.
func (c *SlackClient) UploadFile(ctx context.Context, channelID, threadTS, filename string, data []byte) (string, error) {
	if filename == "" {
		filename = "attachment"
	}
	// Step 1: Request presigned upload URL.
	form := url.Values{
		"filename": {filename},
		"length":   {strconv.Itoa(len(data))},
	}
	var urlResp struct {
		UploadURL string `json:"upload_url"`
		FileID    string `json:"file_id"`
	}
	if err := c.callForm(ctx, "files.getUploadURLExternal", c.botToken, form, &urlResp); err != nil {
		return "", err
	}
	if urlResp.UploadURL == "" || urlResp.FileID == "" {
		return "", errors.New("slack files.getUploadURLExternal returned empty upload_url or file_id")
	}

	// Step 2: Upload raw bytes to upload_url.
	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, urlResp.UploadURL, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	upReq.Header.Set("Content-Type", "application/octet-stream")
	upResp, err := c.http.Do(upReq)
	if err != nil {
		return "", fmt.Errorf("slack external file upload failed: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(upResp.Body, 64<<10))
	_ = upResp.Body.Close()
	if upResp.StatusCode < 200 || upResp.StatusCode >= 300 {
		return "", fmt.Errorf("slack external file upload HTTP %d", upResp.StatusCode)
	}

	// Step 3: Complete upload and share into channel / thread.
	completeBody := map[string]any{
		"files": []map[string]string{
			{"id": urlResp.FileID, "title": filename},
		},
		"channel_id": channelID,
	}
	if threadTS != "" {
		completeBody["thread_ts"] = threadTS
	}
	if err := c.callJSON(ctx, "files.completeUploadExternal", c.botToken, completeBody, nil); err != nil {
		return "", err
	}
	return urlResp.FileID, nil
}

// DownloadFile downloads a private Slack file using SLACK_BOT_TOKEN.
func (c *SlackClient) DownloadFile(ctx context.Context, fileURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.botToken)

	apiParsed, _ := url.Parse(c.apiBase)
	dlClient := *c.http
	dlClient.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		host := strings.ToLower(r.URL.Hostname())
		if host == "files.slack.com" || strings.HasSuffix(host, ".slack.com") || (apiParsed != nil && strings.EqualFold(host, apiParsed.Hostname())) {
			r.Header.Set("Authorization", "Bearer "+c.botToken)
		}
		return nil
	}

	resp, err := dlClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download slack file: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download slack file HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAttachmentDownloadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAttachmentDownloadBytes {
		return nil, fmt.Errorf("slack file exceeds %d bytes limit", maxAttachmentDownloadBytes)
	}
	return data, nil
}
