package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// Entry is a file or directory in a repo listing.
type Entry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"` // file, dir, symlink, submodule
	Size int64  `json:"size"`
}

// Contents reads path on the repo's default branch: a file's bytes, or a
// directory's entries ("" is the root).
func (c *Client) Contents(ctx context.Context, repo, path string) (file []byte, dir []Entry, err error) {
	var parts []string
	for _, p := range strings.Split(strings.Trim(path, "/"), "/") {
		if p != "" {
			parts = append(parts, url.PathEscape(p))
		}
	}
	var raw json.RawMessage
	if err := c.do(ctx, "GET", "/repos/"+repo+"/contents/"+strings.Join(parts, "/"), nil, &raw); err != nil {
		return nil, nil, err
	}
	if len(raw) > 0 && raw[0] == '[' {
		err := json.Unmarshal(raw, &dir)
		return nil, dir, err
	}
	var f struct {
		Type     string `json:"type"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, nil, err
	}
	if f.Type != "file" || f.Encoding != "base64" {
		return nil, nil, fmt.Errorf("%s is a %s, not a readable file (it may be over 1 MB)", path, f.Type)
	}
	b, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(f.Content, "\n", ""))
	return b, nil, err
}
