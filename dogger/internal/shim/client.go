package shim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/frantjc/daggerverse/dogger/internal/stream"
	"github.com/moby/moby/api/types/container"
)

// Client talks to a container's shim.
type Client struct {
	// Addr is the host:port that the shim listens on.
	Addr string
	HTTP *http.Client
}

func (c *Client) url(path string, query url.Values) string {
	u := url.URL{Scheme: "http", Host: c.Addr, Path: path}
	if query != nil {
		u.RawQuery = query.Encode()
	}
	return u.String()
}

// Do sends a request to the shim, returning its response if it is
// successful.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.url(path, query), body)
	if err != nil {
		return nil, err
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
		return nil, &stream.HTTPError{StatusCode: res.StatusCode, Message: strings.TrimSpace(string(b))}
	}
	return res, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	res, err := c.Do(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// State returns the state of the container's main process.
func (c *Client) State(ctx context.Context) (*State, error) {
	state := &State{}
	return state, c.doJSON(ctx, http.MethodGet, "/state", nil, nil, state)
}

// Start starts the container's main process. If it fails to start, the
// returned Result says how, along with the error.
func (c *Client) Start(ctx context.Context) (*Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url("/start", nil), nil)
	if err != nil {
		return nil, err
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK, http.StatusBadRequest:
		result := &Result{}
		if err := json.NewDecoder(res.Body).Decode(result); err != nil {
			return nil, err
		}
		if res.StatusCode == http.StatusBadRequest {
			return result, &stream.HTTPError{StatusCode: res.StatusCode, Message: result.Error}
		}
		return result, nil
	default:
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
		return nil, &stream.HTTPError{StatusCode: res.StatusCode, Message: strings.TrimSpace(string(b))}
	}
}

// Wait waits for the given run of the main process to exit.
func (c *Client) Wait(ctx context.Context, run int) (*Result, error) {
	result := &Result{}
	return result, c.doJSON(ctx, http.MethodGet, "/wait", url.Values{"run": {strconv.Itoa(run)}}, nil, result)
}

// Kill sends a signal to the main process.
func (c *Client) Kill(ctx context.Context, signal string) error {
	return c.doJSON(ctx, http.MethodPost, "/kill", url.Values{"signal": {signal}}, nil, nil)
}

// Stop stops the main process, killing it if it doesn't exit within timeout
// seconds of being sent the signal.
func (c *Client) Stop(ctx context.Context, signal string, timeout *int) error {
	q := url.Values{}
	if signal != "" {
		q.Set("signal", signal)
	}
	if timeout != nil {
		q.Set("t", strconv.Itoa(*timeout))
	}
	return c.doJSON(ctx, http.MethodPost, "/stop", q, nil, nil)
}

func sizeQuery(h, w int) url.Values {
	return url.Values{"h": {strconv.Itoa(h)}, "w": {strconv.Itoa(w)}}
}

// Resize resizes the main process's TTY.
func (c *Client) Resize(ctx context.Context, h, w int) error {
	return c.doJSON(ctx, http.MethodPost, "/resize", sizeQuery(h, w), nil, nil)
}

// Attach attaches to the main process's streams.
func (c *Client) Attach(ctx context.Context, query url.Values) (*stream.Conn, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url("/attach", query), nil)
	if err != nil {
		return nil, err
	}
	return stream.DialUpgrade(ctx, c.Addr, req)
}

// Logs returns the container's logs.
func (c *Client) Logs(ctx context.Context, query url.Values) (*http.Response, error) {
	return c.Do(ctx, http.MethodGet, "/logs", query, nil)
}

// Exec starts a process in the container, attached to its streams.
func (c *Client) Exec(ctx context.Context, cfg ExecConfig) (*stream.Conn, error) {
	b, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url("/exec", nil), bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return stream.DialUpgrade(ctx, c.Addr, req)
}

// ExecDetached starts a process in the container without attaching to it.
func (c *Client) ExecDetached(ctx context.Context, cfg ExecConfig) error {
	cfg.Detach = true
	return c.doJSON(ctx, http.MethodPost, "/exec", nil, cfg, nil)
}

// ExecInspect returns the state of an exec.
func (c *Client) ExecInspect(ctx context.Context, id string) (*ExecState, error) {
	state := &ExecState{}
	return state, c.doJSON(ctx, http.MethodGet, "/exec/"+url.PathEscape(id), nil, nil, state)
}

// ExecResize resizes an exec's TTY.
func (c *Client) ExecResize(ctx context.Context, id string, h, w int) error {
	return c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/exec/%s/resize", url.PathEscape(id)), sizeQuery(h, w), nil, nil)
}

// Run runs a command to completion in the container.
func (c *Client) Run(ctx context.Context, req RunRequest) (*RunResult, error) {
	res := &RunResult{}
	return res, c.doJSON(ctx, http.MethodPost, "/run", nil, req, res)
}

// Top lists the container's processes.
func (c *Client) Top(ctx context.Context) (*container.TopResponse, error) {
	top := &container.TopResponse{}
	return top, c.doJSON(ctx, http.MethodGet, "/top", nil, nil, top)
}
