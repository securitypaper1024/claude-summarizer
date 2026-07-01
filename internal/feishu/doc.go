package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"time"
)

// Client wraps `lark-cli docs` invocations.
type Client struct {
	bin         string
	wikiSpaceID string
	logger      *slog.Logger
}

func New(bin, wikiSpaceID string, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{bin: bin, wikiSpaceID: wikiSpaceID, logger: logger}
}

// Doc is the parsed result of a docs +create call.
type Doc struct {
	Token string
	URL   string
}

type createResponse struct {
	OK   bool `json:"ok"`
	Data struct {
		Document struct {
			DocumentID string `json:"document_id"`
			URL        string `json:"url"`
		} `json:"document"`
	} `json:"data"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// Create creates a new Feishu doc with the given title and markdown body.
//
// Title strategy (preferred path when wiki_space_id is configured):
//   - `wiki +node-create --title "<title>"` to explicitly set the doc title,
//     which avoids the "Untitled" problem caused by lark-cli treating the
//     markdown's first `#` as H1 rather than the title block.
//   - Then `docs +update --command append` writes the markdown body.
//
// Fallback (no wiki_space_id): use `docs +create` and prepend an H1 from the
// title. Title may end up as "Untitled" in this path — wiki integration is
// recommended.
func (c *Client) Create(ctx context.Context, title, markdownBody string) (*Doc, error) {
	cleanTitle := sanitizeTitle(title)

	if c.wikiSpaceID != "" {
		return c.createViaWiki(ctx, cleanTitle, markdownBody)
	}
	return c.createViaDocs(ctx, cleanTitle, markdownBody)
}

// createViaWiki uses wiki +node-create to set the title explicitly, then
// docs +update append for the body. This is the recommended path.
func (c *Client) createViaWiki(ctx context.Context, title, markdownBody string) (*Doc, error) {
	out, err := c.runWithStdin(ctx, "", "wiki", "+node-create",
		"--as", "user",
		"--space-id", c.wikiSpaceID,
		"--obj-type", "docx",
		"--title", title,
		"--format", "json",
	)
	if err != nil {
		// Fall back to docs +create if wiki path fails (e.g. permission issue).
		c.logger.Warn("wiki +node-create failed; falling back to docs +create",
			"err", err.Error())
		return c.createViaDocs(ctx, title, markdownBody)
	}
	var resp struct {
		OK   bool `json:"ok"`
		Data struct {
			NodeToken string `json:"node_token"`
			ObjToken  string `json:"obj_token"`
			Title     string `json:"title"`
			URL       string `json:"url"`
		} `json:"data"`
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}
	if jerr := json.Unmarshal(out, &resp); jerr != nil {
		return nil, fmt.Errorf("parse wiki +node-create response: %w; body=%s", jerr, truncate(string(out), 400))
	}
	if !resp.OK || resp.Data.ObjToken == "" {
		msg := "unknown"
		if resp.Error != nil {
			msg = resp.Error.Type + ": " + resp.Error.Message
		}
		c.logger.Warn("wiki +node-create non-OK; falling back to docs +create", "err", msg)
		return c.createViaDocs(ctx, title, markdownBody)
	}

	docToken := resp.Data.ObjToken
	nodeToken := resp.Data.NodeToken

	// Append the markdown body.
	bodyMD := strings.TrimSpace(markdownBody)
	if bodyMD != "" {
		if err := c.Append(ctx, docToken, bodyMD); err != nil {
			return nil, fmt.Errorf("append body after wiki +node-create: %w", err)
		}
	}

	// Prefer the URL from the response; fall back to synthesized form.
	wikiURL := resp.Data.URL
	if wikiURL == "" {
		wikiURL = c.synthesizeWikiURL(nodeToken)
	}
	c.logger.Info("wiki node created",
		"doc_token", docToken,
		"wiki_node_token", nodeToken,
		"title", title)
	return &Doc{
		Token: docToken,
		URL:   wikiURL,
	}, nil
}

// createViaDocs is the legacy path: docs +create with H1 prefix.
func (c *Client) createViaDocs(ctx context.Context, title, markdownBody string) (*Doc, error) {
	content := "# " + title + "\n\n" + strings.TrimSpace(markdownBody)
	out, err := c.runWithStdin(ctx, content, "docs", "+create",
		"--api-version", "v2",
		"--doc-format", "markdown",
		"--as", "user",
		"--content", "-",
		"--format", "json",
	)
	if err != nil {
		return nil, fmt.Errorf("docs +create: %w", err)
	}
	var resp createResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("parse docs +create response: %w; body=%s", err, truncate(string(out), 400))
	}
	if !resp.OK || resp.Data.Document.DocumentID == "" {
		msg := "unknown error"
		if resp.Error != nil {
			msg = resp.Error.Type + ": " + resp.Error.Message
		}
		return nil, fmt.Errorf("docs +create failed: %s", msg)
	}
	doc := &Doc{
		Token: resp.Data.Document.DocumentID,
		URL:   resp.Data.Document.URL,
	}
	if c.wikiSpaceID != "" {
		if wikiNodeToken, mErr := c.moveToWiki(ctx, doc.Token); mErr != nil {
			c.logger.Warn("wiki move failed; doc stays in Drive",
				"doc_token", doc.Token, "err", mErr.Error())
		} else if wikiNodeToken != "" {
			if wikiURL := rewriteToWiki(doc.URL, wikiNodeToken); wikiURL != "" {
				doc.URL = wikiURL
			}
		}
	}
	return doc, nil
}

// synthesizeWikiURL builds a /wiki/<node_token> URL. We don't have a host name
// handy; lark-cli's response from +node-create doesn't return a full URL, so
// callers wanting a clickable link should keep the one from fetch/list.
// For our purposes (logging + state.json), this format is recognizable.
func (c *Client) synthesizeWikiURL(nodeToken string) string {
	if nodeToken == "" {
		return ""
	}
	return "https://my.feishu.cn/wiki/" + nodeToken
}

// rewriteToWiki replaces the docx token segment in a feishu URL with the wiki
// node token. Returns "" if the input URL cannot be safely rewritten.
func rewriteToWiki(docxURL, wikiNodeToken string) string {
	if docxURL == "" || wikiNodeToken == "" {
		return ""
	}
	idx := strings.Index(docxURL, "/docx/")
	if idx < 0 {
		return ""
	}
	return docxURL[:idx] + "/wiki/" + wikiNodeToken
}

// moveToWiki moves a Drive docx into the configured wiki space via
// `lark-cli wiki +move`. Returns the wiki node token (used to build the wiki URL).
func (c *Client) moveToWiki(ctx context.Context, docToken string) (string, error) {
	out, err := c.runWithStdin(ctx, "", "wiki", "+move",
		"--as", "user",
		"--obj-token", docToken,
		"--obj-type", "docx",
		"--target-space-id", c.wikiSpaceID,
		"--format", "json",
	)
	if err != nil {
		return "", fmt.Errorf("wiki +move: %w", err)
	}
	var probe struct {
		OK   bool `json:"ok"`
		Data struct {
			NodeToken  string `json:"node_token"`
			WikiToken  string `json:"wiki_token"`
			TargetSpace string `json:"target_space_id"`
		} `json:"data"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}
	if jerr := json.Unmarshal(out, &probe); jerr != nil {
		return "", fmt.Errorf("parse wiki +move response: %w; body=%s", jerr, truncate(string(out), 400))
	}
	if !probe.OK {
		msg := "unknown"
		if probe.Error != nil {
			msg = probe.Error.Message
		}
		return "", fmt.Errorf("wiki move rejected: %s", msg)
	}
	if probe.Data.NodeToken == "" {
		probe.Data.NodeToken = probe.Data.WikiToken
	}
	return probe.Data.NodeToken, nil
}

// Append appends markdown content to an existing doc, returning no payload.
func (c *Client) Append(ctx context.Context, docToken, markdownBody string) error {
	return c.update(ctx, docToken, markdownBody, "append")
}

// Overwrite replaces the entire doc body with the given markdown and sets the
// doc title. Used by the v2 daily mode to regenerate a day's document in place.
//
// docs +update has no --title flag, and a plain overwrite resets the docx title
// to "Untitled" (this was the daily-doc title bug). lark-cli's markdown importer
// consumes a leading <title>…</title> element as the document title — the same
// mechanism `docs +create --title` uses internally — so we prepend it on every
// overwrite to keep the title correct across regenerations.
func (c *Client) Overwrite(ctx context.Context, docToken, title, markdownBody string) error {
	body := markdownBody
	if strings.TrimSpace(title) != "" {
		body = "<title>" + title + "</title>\n\n" + markdownBody
	}
	return c.update(ctx, docToken, body, "overwrite")
}

// update runs `docs +update --command <command>` with a markdown body via stdin.
// command is "append" (add to end) or "overwrite" (replace whole body).
func (c *Client) update(ctx context.Context, docToken, markdownBody, command string) error {
	if strings.TrimSpace(markdownBody) == "" {
		return nil
	}
	out, err := c.runWithStdin(ctx, markdownBody, "docs", "+update",
		"--api-version", "v2",
		"--doc", docToken,
		"--command", command,
		"--doc-format", "markdown",
		"--as", "user",
		"--content", "-",
		"--format", "json",
	)
	if err != nil {
		return fmt.Errorf("docs +update %s: %w", command, err)
	}
	// best-effort: parse and surface non-OK
	var probe struct {
		OK    bool `json:"ok"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}
	if jerr := json.Unmarshal(out, &probe); jerr == nil && !probe.OK && probe.Error != nil {
		return fmt.Errorf("docs +update %s failed: %s", command, probe.Error.Message)
	}
	return nil
}

// run executes lark-cli with a timeout. Retries once on token-refresh errors
// (lark-cli auto-refreshes on first call after expiry).
func (c *Client) runWithStdin(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	out, err := c.runOnce(cctx, stdin, args...)
	if err == nil {
		return out, nil
	}
	lower := strings.ToLower(err.Error() + " " + string(out))
	if strings.Contains(lower, "needs_refresh") ||
		strings.Contains(lower, "auth") ||
		strings.Contains(lower, "token") {
		c.logger.Warn("lark-cli transient error, retrying once", "err", err.Error())
		select {
		case <-time.After(2 * time.Second):
		case <-cctx.Done():
		}
		return c.runOnce(cctx, stdin, args...)
	}
	return out, err
}

func (c *Client) runOnce(ctx context.Context, stdin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.bin, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.Bytes(), fmt.Errorf("%w; stderr: %s", err, truncate(strings.TrimSpace(stderr.String()), 400))
	}
	return stdout.Bytes(), nil
}

func sanitizeTitle(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "#", "")
	if len([]rune(s)) > 50 {
		s = string([]rune(s)[:50]) + "..."
	}
	return strings.TrimSpace(s)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
