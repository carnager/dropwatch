// Package karma talks to a Karma Soulseek daemon (karmad) over its HTTP API.
package karma

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrAlreadyWished is returned when a query is already on Karma's wishlist.
var ErrAlreadyWished = errors.New("karma: already on wishlist")

// Status is the subset of /api/v1/status dropwatch cares about.
type Status struct {
	Version    string `json:"version"`
	Username   string `json:"username"`
	Connection struct {
		State string `json:"state"`
	} `json:"connection"`
}

// Search is returned by POST /api/v1/searches.
type Search struct {
	ID    uint32 `json:"id"`
	Query string `json:"query"`
}

// Wish is returned by /api/v1/wishes.
type Wish struct {
	ID       int64  `json:"id"`
	Query    string `json:"query"`
	Lossless bool   `json:"lossless"`
}

// Client calls a single karmad instance.
type Client struct {
	server string
	token  string
	http   *http.Client
}

// New returns a client for a Karma daemon at server (e.g. http://127.0.0.1:5030).
func New(server, token string) *Client {
	return &Client{
		server: strings.TrimRight(strings.TrimSpace(server), "/"),
		token:  token,
		http:   &http.Client{Timeout: 20 * time.Second},
	}
}

// BuildQuery formats an artist and release title into a clean Soulseek query,
// collapsing extra whitespace the same way karmad does.
func BuildQuery(artist, title string) string {
	return strings.Join(strings.Fields(artist+" "+title), " ")
}

// Status checks connectivity and authentication via GET /api/v1/status.
func (c *Client) Status(ctx context.Context) (Status, error) {
	var st Status
	err := c.do(ctx, http.MethodGet, "/api/v1/status", nil, &st, http.StatusOK)
	return st, err
}

// Search starts a search via POST /api/v1/searches.
func (c *Client) Search(ctx context.Context, query string) (Search, error) {
	var s Search
	err := c.do(ctx, http.MethodPost, "/api/v1/searches", struct {
		Query string `json:"query"`
	}{Query: query}, &s, http.StatusCreated, http.StatusOK)
	return s, err
}

// Wishes returns all wishes via GET /api/v1/wishes.
func (c *Client) Wishes(ctx context.Context) ([]Wish, error) {
	var ws []Wish
	err := c.do(ctx, http.MethodGet, "/api/v1/wishes", nil, &ws, http.StatusOK)
	return ws, err
}

// AddWish adds a query to Karma's wishlist via POST /api/v1/wishes.
// Returns ErrAlreadyWished if Karma responds with 409 Conflict.
func (c *Client) AddWish(ctx context.Context, query string, lossless bool) (Wish, error) {
	var w Wish
	err := c.do(ctx, http.MethodPost, "/api/v1/wishes", struct {
		Query    string `json:"query"`
		Lossless bool   `json:"lossless"`
	}{Query: query, Lossless: lossless}, &w, http.StatusCreated, http.StatusOK)
	return w, err
}

func (c *Client) do(ctx context.Context, method, path string, reqBody, dst any, okCodes ...int) error {
	var body io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.server+path, body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Keep the request URL out of the error message.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("karma: %w", err)
	}
	defer resp.Body.Close()

	for _, code := range okCodes {
		if resp.StatusCode == code {
			if dst != nil {
				if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(dst); err != nil {
					return fmt.Errorf("karma: invalid response: %w", err)
				}
			}
			return nil
		}
	}

	if resp.StatusCode == http.StatusConflict && path == "/api/v1/wishes" {
		return ErrAlreadyWished
	}

	var e struct {
		Error string `json:"error"`
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		return fmt.Errorf("karma: %s (%s)", e.Error, resp.Status)
	}
	return fmt.Errorf("karma: server returned %s", resp.Status)
}
