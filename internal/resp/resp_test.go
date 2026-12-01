package resp

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// serve answers each command read from the server end of a pipe with the next canned reply,
// and records the raw request.
func serve(t *testing.T, replies ...string) (*Conn, chan string) {
	t.Helper()
	client, server := net.Pipe()
	got := make(chan string, len(replies))
	go func() {
		defer server.Close()
		r := bufio.NewReader(server)
		for _, rep := range replies {
			req, err := readCommand(r)
			if err != nil {
				return
			}
			got <- req
			if _, err := io.WriteString(server, rep); err != nil {
				return
			}
		}
	}()
	c := NewConn(client)
	t.Cleanup(func() { c.Close() })
	return c, got
}

// readCommand reads one RESP array of bulk strings and returns it verbatim.
func readCommand(r *bufio.Reader) (string, error) {
	head, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	n := int(head[1] - '0')
	out := head
	for i := 0; i < 2*n; i++ {
		l, err := r.ReadString('\n')
		if err != nil {
			return "", err
		}
		out += l
	}
	return out, nil
}

func TestDoEncodesCommandAndDecodesReplies(t *testing.T) {
	c, got := serve(t, "+OK\r\n", "$5\r\nh\r\nlo\r\n", "$-1\r\n", ":1\r\n", "-NOAUTH Authentication required.\r\n")
	ctx := context.Background()

	if v, err := c.Do(ctx, "SET", "k", "v"); err != nil || v != "OK" {
		t.Fatalf("SET = %v, %v", v, err)
	}
	if req := <-got; req != "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$1\r\nv\r\n" {
		t.Errorf("request = %q", req)
	}
	if v, err := c.Do(ctx, "GET", "k"); err != nil || v != "h\r\nlo" { // bulk may hold CRLF
		t.Errorf("GET = %q, %v", v, err)
	}
	if v, err := c.Do(ctx, "GET", "missing"); err != nil || v != nil {
		t.Errorf("GET missing = %v, %v; want nil", v, err)
	}
	if v, err := c.Do(ctx, "DEL", "k"); err != nil || v != int64(1) {
		t.Errorf("DEL = %v, %v", v, err)
	}
	var rerr Error
	if _, err := c.Do(ctx, "GET", "k"); !errors.As(err, &rerr) || string(rerr) != "NOAUTH Authentication required." {
		t.Errorf("error reply = %v", err)
	}
}

func TestDoRejectsMalformedReplies(t *testing.T) {
	for _, rep := range []string{"*1\r\n$1\r\na\r\n", "$3\r\nabcde", "+OK\n", ":x\r\n", "$-2\r\n"} {
		c, _ := serve(t, rep)
		if v, err := c.Do(context.Background(), "PING"); err == nil {
			t.Errorf("reply %q: got %v, want error", rep, v)
		}
	}
}

func TestDoRefusesOversizedRepliesBeforeReadingThem(t *testing.T) {
	for _, rep := range []string{
		"$" + strconv.Itoa(maxBulk+1) + "\r\n", // body never sent: must fail on the length alone
		"+" + strings.Repeat("x", maxLine) + "\r\n",
	} {
		c, _ := serve(t, rep)
		if _, err := c.Do(context.Background(), "GET", "k"); err == nil || !strings.Contains(err.Error(), "limit") && !strings.Contains(err.Error(), "longer than") {
			t.Errorf("reply of %d bytes: err = %v, want size error", len(rep), err)
		}
	}
}

func TestConnIsUnusableAfterFailedExchange(t *testing.T) {
	c, _ := serve(t, "+OK\n", "+OK\r\n")
	if _, err := c.Do(context.Background(), "PING"); err == nil {
		t.Fatal("want malformed reply error")
	}
	if _, err := c.Do(context.Background(), "PING"); err == nil || !strings.Contains(err.Error(), "unusable") {
		t.Errorf("second Do after a broken exchange: %v", err)
	}

	c, _ = serve(t, "-ERR wrong\r\n", "+OK\r\n")
	if _, err := c.Do(context.Background(), "BAD"); err == nil {
		t.Fatal("want error reply")
	}
	if v, err := c.Do(context.Background(), "PING"); err != nil || v != "OK" {
		t.Errorf("an error reply must leave the connection usable: %v, %v", v, err)
	}
}

func TestDoHonoursCancellation(t *testing.T) {
	client, server := net.Pipe() // the server never answers
	t.Cleanup(func() { server.Close() })
	go func() { _, _ = io.Copy(io.Discard, server) }()
	c := NewConn(client)
	defer c.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Do(ctx, "SET", "k", "v"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled before sending: %v", err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	if _, err := c.Do(ctx, "GET", "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled while waiting for the reply: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("cancellation took %v", d)
	}
}
