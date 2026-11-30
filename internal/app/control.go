package app

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"time"
)

// ServeControl listens on the loopback control address and executes a tiny set
// of commands against the running agent:
//
//	paste  - apply the pending remote clipboard item to the local clipboard
//	status - describe what is currently pending
//
// The trigger is what makes "metadata sync + fetch on demand" usable: the agent
// never touches the local clipboard by itself when auto_apply is disabled.
func (a *Agent) ServeControl(ctx context.Context) {
	addr := a.config.ControlAddr
	if addr == "" {
		return
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		a.logger.Error("control listener failed", "addr", addr, "error", err)
		return
	}
	a.logger.Info("control listener ready", "addr", addr)
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go a.handleControlConn(conn)
	}
}

func (a *Agent) handleControlConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Minute))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return
	}
	switch strings.TrimSpace(line) {
	case "paste":
		if err := a.ApplyPending(); err != nil {
			fmt.Fprintf(conn, "error: %v\n", err)
			return
		}
		fmt.Fprintln(conn, "ok")
	case "status":
		fmt.Fprintln(conn, a.PendingDescription())
	default:
		fmt.Fprintln(conn, "usage: paste | status")
	}
}

// SendControl issues a control command to a running agent.
func SendControl(addr string, command string) (string, error) {
	if addr == "" {
		addr = "127.0.0.1:17890"
	}
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return "", fmt.Errorf("connect agent control %s (is the agent running?): %w", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Minute))
	if _, err := fmt.Fprintf(conn, "%s\n", command); err != nil {
		return "", fmt.Errorf("send control command: %w", err)
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil && reply == "" {
		return "", fmt.Errorf("read control reply: %w", err)
	}
	return strings.TrimSpace(reply), nil
}
