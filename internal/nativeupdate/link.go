// Package nativeupdate carries only bounded version metadata over a private,
// inherited launcher socket. The gateway never has a process-control endpoint.
package nativeupdate

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"sync"
	"time"
)

const ControlEnv = "AISTUDIO_NATIVE_CONTROL"
const Repo = "zhu748/aistudio-api"

type Request struct {
	RunID, Attempt int64
	Digest         string
	Action         string
	Tag            string
	Commit         string
}
type Reply struct {
	Digest         string `json:"digest,omitempty"`
	CleanupPending bool   `json:"cleanup_pending,omitempty"`
	Tag            string `json:"tag,omitempty"`
	Commit         string `json:"commit,omitempty"`
	Outcome        string `json:"outcome,omitempty"`
	Error          string `json:"error,omitempty"`
}

type Client struct {
	mu      sync.Mutex
	link    net.Conn
	decoder *json.Decoder
}

func Connect(sha string) (*Client, error) {
	f := os.NewFile(3, "aistudio-launcher")
	if f == nil {
		return nil, errors.New("missing launcher descriptor")
	}
	conn, err := net.FileConn(f)
	f.Close()
	if err != nil {
		return nil, err
	}
	if _, ok := conn.(*net.UnixConn); !ok {
		conn.Close()
		return nil, errors.New("invalid launcher descriptor")
	}
	c := &Client{link: conn, decoder: json.NewDecoder(conn)}
	if r := c.Call(Request{Action: "hello", Commit: sha}); r.Error != "" || r.Commit != sha {
		conn.Close()
		return nil, errors.New("launcher identity mismatch")
	}
	return c, nil
}

func (c *Client) Call(q Request) Reply {
	c.mu.Lock()
	defer c.mu.Unlock()
	timeout := 10 * time.Second
	switch q.Action {
	case "check", "activate":
		timeout = 35 * time.Second
	case "prepare":
		timeout = 90 * time.Second
	case "ready":
		// Allow the 15-second health window plus journal I/O.
		timeout = 45 * time.Second
	}
	var r Reply
	if c.link.SetDeadline(time.Now().Add(timeout)) != nil || json.NewEncoder(c.link).Encode(q) != nil || c.decoder.Decode(&r) != nil {
		c.link.Close()
		return Reply{Error: "启动器不可用，请在主机核实状态。"}
	}
	return r
}
