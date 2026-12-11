package stream

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/moby/moby/api/types"
)

// ContentType returns the media type of a process's streams: raw for a TTY,
// multiplexed otherwise.
func ContentType(tty bool) string {
	if tty {
		return types.MediaTypeRawStream
	}
	return types.MediaTypeMultiplexedStream
}

// Conn is a hijacked connection: reads drain anything that was buffered while
// reading the HTTP request or response first.
type Conn struct {
	net.Conn
	r *bufio.Reader
}

func (c *Conn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

// CloseWrite half-closes the connection, if it can be.
func (c *Conn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// Hijack takes over the connection of r, responding as Docker does to a
// request for an attached stream: with 101 UPGRADED if the client asked to
// upgrade the connection, or 200 OK otherwise.
func Hijack(w http.ResponseWriter, r *http.Request, contentType string) (*Conn, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("connection cannot be hijacked")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	// Clear any deadline the server set on the connection.
	_ = conn.SetDeadline(time.Time{})

	if _, upgrade := r.Header["Upgrade"]; upgrade {
		fmt.Fprintf(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: %s\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n", contentType)
	} else {
		fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: %s\r\n\r\n", contentType)
	}

	return &Conn{Conn: conn, r: rw.Reader}, nil
}

// DialUpgrade sends req over a new connection to addr, asking to upgrade it,
// and returns the connection once the server agrees.
func DialUpgrade(ctx context.Context, addr string, req *http.Request) (*Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	req.Host = addr
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if res.StatusCode != http.StatusSwitchingProtocols && res.StatusCode != http.StatusOK {
		defer conn.Close()
		body, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
		return nil, &HTTPError{StatusCode: res.StatusCode, Message: strings.TrimSpace(string(body))}
	}

	return &Conn{Conn: conn, r: br}, nil
}

// HTTPError is an unsuccessful HTTP response.
type HTTPError struct {
	StatusCode int
	Message    string
}

func (e *HTTPError) Error() string {
	if e.Message == "" {
		return http.StatusText(e.StatusCode)
	}
	return e.Message
}

// Splice copies between a client's connection and a process's: the process's
// output to the client until it ends, and, if stdin, the client's input to the
// process, half-closing the process's side when the client's input ends.
func Splice(client, process *Conn, stdin bool) {
	if stdin {
		go func() {
			_, _ = io.Copy(process, client)
			_ = process.CloseWrite()
		}()
	}
	_, _ = io.Copy(client, process)
}
