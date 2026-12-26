// Package wxapi is a small client of the WX-ONE GraphQL API: the operations
// the cloud controller needs, nothing else.
package wxapi

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Error is an error the API answered.
type Error struct {
	Message string
	Code    string
}

func (e *Error) Error() string { return fmt.Sprintf("WX-ONE API: %s (%s)", e.Message, e.Code) }

// IsNotFound: the API says that the object does not exist. Nothing else (a
// refused login, a timeout, an empty answer) counts as "not there".
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == "NOT_FOUND"
}

// Client talks to the API with an API key and logs in again when the
// session has ended.
type Client struct {
	Host      string
	Username  string
	Password  string
	ProjectID string
	HTTP      *http.Client

	mu     sync.Mutex
	cookie string
}

// New returns a client for one project.
func New(host, username, password, projectID string) *Client {
	return &Client{
		Host: strings.TrimRight(host, "/"), Username: username, Password: password, ProjectID: projectID,
		HTTP: &http.Client{Timeout: 60 * time.Second},
	}
}

func (c *Client) post(ctx context.Context, path, cookie string, in, out any) (*http.Response, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Host+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return res, err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return res, fmt.Errorf("WX-ONE API %s: HTTP %d, no JSON", path, res.StatusCode)
	}
	return res, nil
}

func sum(s string) string {
	h := sha512.Sum512([]byte(s))
	return hex.EncodeToString(h[:])
}

const loginTries = 8

var loginWait = 500 * time.Millisecond

// login answers the challenge; the password itself is never sent.
func (c *Client) login(ctx context.Context) (string, error) {
	var ch struct {
		Salt, Challenge, Date string
		Rounds                int
	}
	// Only one login of a key may be under way: while another program logs in
	// with the same one the API answers 409.
	for try := 1; ; try++ {
		res, err := c.post(ctx, "/challenge", "", map[string]string{"username": c.Username}, &ch)
		if err == nil && res.StatusCode != http.StatusConflict {
			break
		}
		if res == nil || res.StatusCode != http.StatusConflict {
			return "", err
		}
		if try == loginTries {
			return "", errors.New("WX-ONE API: another login with this API key is under way")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(loginWait + rand.N(loginWait)):
		}
	}
	if ch.Challenge == "" {
		return "", errors.New("WX-ONE API: login refused")
	}
	prefix := ch.Challenge + ch.Date + "wizardtales.com"
	hash := sum(prefix + sum(strings.ToUpper(c.Password)+ch.Salt))
	for i := 1; i < ch.Rounds; i++ {
		hash = sum(prefix + hash)
	}
	var ignored any
	res, err := c.post(ctx, "/login", "", map[string]string{"username": c.Username, "password": hash}, &ignored)
	if err != nil {
		return "", err
	}
	if res.StatusCode >= 400 || len(res.Cookies()) == 0 {
		return "", fmt.Errorf("WX-ONE API: login refused (HTTP %d)", res.StatusCode)
	}
	var cookies []string
	for _, k := range res.Cookies() {
		cookies = append(cookies, k.Name+"="+k.Value)
	}
	return strings.Join(cookies, "; "), nil
}

// session returns the current cookie, or logs in when stale is the one held.
func (c *Client) session(ctx context.Context, stale string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cookie == "" || c.cookie == stale {
		cookie, err := c.login(ctx)
		if err != nil {
			return "", err
		}
		c.cookie = cookie
	}
	return c.cookie, nil
}

// do runs one operation. field is the operation's name in the answer.
func (c *Client) do(ctx context.Context, query, field string, vars map[string]any, msg, page any) error {
	if vars == nil {
		vars = map[string]any{}
	}
	vars["projectId"] = c.ProjectID
	var stale string
	for attempt := 0; ; attempt++ {
		cookie, err := c.session(ctx, stale)
		if err != nil {
			return err
		}
		var out struct {
			Data   map[string]json.RawMessage
			Errors []struct {
				Message    string
				Extensions struct{ Code string }
			}
		}
		res, err := c.post(ctx, "/graphql", cookie, map[string]any{"query": query, "variables": vars}, &out)
		if res != nil && res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			stale = cookie
			continue
		}
		if err != nil {
			return err
		}
		if len(out.Errors) > 0 {
			e := out.Errors[0]
			// an ended session and a missing permission both come as
			// "forbidden": a new login tells them apart
			if attempt == 0 && (e.Extensions.Code == "FORBIDDEN" || e.Extensions.Code == "UNAUTHENTICATED") {
				stale = cookie
				continue
			}
			return &Error{Message: e.Message, Code: e.Extensions.Code}
		}
		var answer struct {
			Code       int
			Err        string
			Msg        json.RawMessage
			Pagination json.RawMessage
		}
		raw, ok := out.Data[field]
		if !ok || string(raw) == "null" {
			return fmt.Errorf("WX-ONE API: %s answered nothing", field)
		}
		if err := json.Unmarshal(raw, &answer); err != nil {
			return fmt.Errorf("WX-ONE API: %s: %w", field, err)
		}
		if answer.Code >= 400 {
			code := fmt.Sprint(answer.Code)
			if answer.Code == http.StatusNotFound {
				code = "NOT_FOUND"
			}
			return &Error{Message: answer.Err, Code: code}
		}
		if msg != nil && len(answer.Msg) > 0 {
			if err := json.Unmarshal(answer.Msg, msg); err != nil {
				return fmt.Errorf("WX-ONE API: %s: %w", field, err)
			}
		}
		if page != nil && len(answer.Pagination) > 0 {
			return json.Unmarshal(answer.Pagination, page)
		}
		return nil
	}
}
