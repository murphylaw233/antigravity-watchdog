//go:build windows

package ipc

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/Microsoft/go-winio"
)

const (
	defaultCallTimeout   = 300 * time.Millisecond
	defaultServerTimeout = 5 * time.Second
	pipeBufferBytes      = 64 * 1024
	maxMessageBytes      = 4 * 1024 * 1024
)

// HandlerFunc processes a single decoded IPC Message and produces a Reply.
type HandlerFunc func(msg Message) Reply

// Listen creates a secure local-only named pipe listener on PipeName using sddl.
// winio.ListenPipe unconditionally sets FILE_PIPE_REJECT_REMOTE_CLIENTS when creating the pipe.
func Listen(sddl string, handler HandlerFunc) (net.Listener, error) {
	return ListenOn(PipeName, sddl, handler)
}

// ListenOn creates a secure local-only named pipe listener on pipeName using sddl.
func ListenOn(pipeName, sddl string, handler HandlerFunc) (net.Listener, error) {
	if pipeName == "" {
		return nil, errors.New("pipe name cannot be empty")
	}
	if sddl == "" {
		sddl = BuildPipeSDDL("")
	}
	ln, err := winio.ListenPipe(pipeName, &winio.PipeConfig{
		SecurityDescriptor: sddl,
		InputBufferSize:    pipeBufferBytes,
		OutputBufferSize:   pipeBufferBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("listen pipe %q: %w", pipeName, err)
	}

	go acceptLoop(ln, handler)
	return ln, nil
}

func acceptLoop(ln net.Listener, handler HandlerFunc) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go serveConn(conn, handler)
	}
}

func serveConn(conn net.Conn, handler HandlerFunc) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(defaultServerTimeout))

	line, err := readLineJSON(conn)
	if err != nil {
		writeReply(conn, Reply{OK: false, Error: err.Error()})
		return
	}

	var msg Message
	if err := json.Unmarshal(line, &msg); err != nil {
		writeReply(conn, Reply{OK: false, Error: fmt.Sprintf("invalid json: %v", err)})
		return
	}

	var reply Reply
	if handler == nil {
		reply = Reply{OK: false, Error: "no handler configured"}
	} else {
		reply = handler(msg)
	}
	writeReply(conn, reply)
}

// Call connects to pipeName, sends msg as newline-delimited JSON, and reads a single Reply within timeout.
func Call(pipeName string, msg Message, timeout time.Duration) (Reply, error) {
	if pipeName == "" {
		return Reply{}, errors.New("pipe name cannot be empty")
	}
	if timeout <= 0 {
		timeout = defaultCallTimeout
	}

	deadline := time.Now().Add(timeout)
	conn, err := winio.DialPipe(pipeName, &timeout)
	if err != nil {
		return Reply{}, err
	}
	defer conn.Close()

	_ = conn.SetDeadline(deadline)

	payload, err := json.Marshal(msg)
	if err != nil {
		return Reply{}, fmt.Errorf("marshal message: %w", err)
	}
	payload = append(payload, '\n')
	if err := writeAll(conn, payload); err != nil {
		return Reply{}, fmt.Errorf("write message: %w", err)
	}

	line, err := readLineJSON(conn)
	if err != nil {
		return Reply{}, fmt.Errorf("read reply: %w", err)
	}

	var reply Reply
	if err := json.Unmarshal(line, &reply); err != nil {
		return Reply{}, fmt.Errorf("parse reply: %w", err)
	}
	return reply, nil
}

func readLineJSON(r io.Reader) ([]byte, error) {
	br := bufio.NewReaderSize(io.LimitReader(r, maxMessageBytes), 16*1024)
	line, err := br.ReadBytes('\n')
	trimmed := bytes.TrimSpace(line)
	if err != nil && (!errors.Is(err, io.EOF) || len(trimmed) == 0) {
		return nil, err
	}
	return trimmed, nil
}

func writeReply(conn net.Conn, reply Reply) {
	data, err := json.Marshal(reply)
	if err != nil {
		data = []byte(`{"ok":false,"error":"marshal reply failed"}`)
	}
	data = append(data, '\n')
	_ = writeAll(conn, data)
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}
