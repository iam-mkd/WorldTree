// Package resp is a minimal Redis client (RESP2): commands in, simple replies out. It is
// what `doctor --prove` needs for its sentinel key, and no more.
package resp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// Limits on what the server may send: the sentinel only needs short tokens and status
// replies, so anything larger is refused before it is read or allocated.
const (
	maxLine = 4096     // reply line, including CRLF (the bufio buffer size)
	maxBulk = 64 << 10 // bulk string body
)

// Error is an error reply from the server ("-ERR ...", "-NOAUTH ...").
type Error string

func (e Error) Error() string { return "redis: " + string(e) }

// Conn is one connection. It is not safe for concurrent use. After a failed exchange
// (I/O error, timeout, cancellation, malformed reply) the stream position is unknown, so
// every later Do fails; a Redis error reply is a complete exchange and does not count.
type Conn struct {
	c      net.Conn
	r      *bufio.Reader
	broken error
}

// Dial connects to addr (host:port).
func Dial(ctx context.Context, addr string) (*Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return NewConn(c), nil
}

// NewConn wraps an established connection.
func NewConn(c net.Conn) *Conn {
	return &Conn{c: c, r: bufio.NewReaderSize(c, maxLine)}
}

// Close closes the connection.
func (c *Conn) Close() error { return c.c.Close() }

// Do sends one command and returns its reply: a string (simple or bulk), nil (null bulk),
// an int64 (integer), or an Error. Array replies are not supported. Cancelling ctx
// interrupts the exchange; without a deadline in ctx it is bounded by 10 seconds.
func (c *Conn) Do(ctx context.Context, args ...string) (any, error) {
	if c.broken != nil {
		return nil, fmt.Errorf("redis: connection unusable after an earlier failure: %w", c.broken)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v, err := c.do(ctx, args)
	var rerr Error
	if err != nil && !errors.As(err, &rerr) {
		c.broken = err
	}
	return v, err
}

func (c *Conn) do(ctx context.Context, args []string) (any, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(10 * time.Second)
	}
	if err := c.c.SetDeadline(deadline); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.c.SetDeadline(time.Unix(1, 0)) }) // unblock I/O now
	defer stop()
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	_, err := io.WriteString(c.c, b.String())
	if err == nil {
		var v any
		if v, err = c.reply(); err == nil {
			return v, nil
		}
	}
	if cerr := ctx.Err(); cerr != nil {
		return nil, errors.Join(cerr, err)
	}
	return nil, err
}

func (c *Conn) reply() (any, error) {
	line, err := c.line()
	if err != nil {
		return nil, err
	}
	if line == "" {
		return nil, errors.New("redis: empty reply line")
	}
	switch body := line[1:]; line[0] {
	case '+':
		return body, nil
	case '-':
		return nil, Error(body)
	case ':':
		n, err := strconv.ParseInt(body, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("redis: bad integer reply %q", body)
		}
		return n, nil
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil || n < -1 || n > maxBulk {
			return nil, fmt.Errorf("redis: bad or oversized bulk length %q (limit %d)", body, maxBulk)
		}
		if n == -1 {
			return nil, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(c.r, buf); err != nil {
			return nil, err
		}
		if string(buf[n:]) != "\r\n" {
			return nil, errors.New("redis: bulk reply not terminated by CRLF")
		}
		return string(buf[:n]), nil
	default:
		return nil, fmt.Errorf("redis: unsupported reply type %q", line[0])
	}
}

// line reads one CRLF-terminated line of at most maxLine bytes.
func (c *Conn) line() (string, error) {
	s, err := c.r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return "", fmt.Errorf("redis: reply line longer than %d bytes", maxLine)
	}
	if err != nil {
		return "", err
	}
	if len(s) < 2 || s[len(s)-2] != '\r' {
		return "", errors.New("redis: reply line not terminated by CRLF")
	}
	return string(s[:len(s)-2]), nil
}
