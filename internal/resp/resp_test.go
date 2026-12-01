package resp

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"testing"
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
