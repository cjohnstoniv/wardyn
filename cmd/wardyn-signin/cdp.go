// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// cdp speaks the DevTools protocol over --remote-debugging-pipe: the browser
// reads fd 3 and writes fd 4, one JSON message per NUL. Never a debugging
// port: loopback is shared with the agent. One reader hands each reply to the
// call waiting on its id, so a command the browser never answers costs only
// its own caller (cdpCallTimeout), never the calls after it.
type cdp struct {
	wmu  sync.Mutex // serialises writes and id allocation
	w    io.Writer
	next int

	mu      sync.Mutex // guards waiting and readErr
	waiting map[int]chan cdpMessage
	readErr error
}

// durVar is a duration that tests shorten: atomic, since a test's restore can run while a control-socket
// goroutine it started still reads the value.
type durVar struct{ ns atomic.Int64 }

func newDurVar(d time.Duration) *durVar { v := &durVar{}; v.set(d); return v }
func (v *durVar) get() time.Duration    { return time.Duration(v.ns.Load()) }
func (v *durVar) set(d time.Duration)   { v.ns.Store(int64(d)) }

// cdpCallTimeout is how long one command waits for its reply. Tests shorten it.
var cdpCallTimeout = newDurVar(30 * time.Second)

// ctlSlack is the room each end of the control socket leaves past
// cdpCallTimeout. The server's deadline must outlast the call, or a reply it
// owes ("did not answer within") cannot be written. The caller's must outlast
// the server's, or it reads its own timeout in place of that reply.
var ctlSlack = newDurVar(5 * time.Second) // tests shorten it

func ctlServerDeadline() time.Duration { return cdpCallTimeout.get() + ctlSlack.get() }
func ctlClientDeadline() time.Duration { return cdpCallTimeout.get() + 2*ctlSlack.get() }

func newCDP(w io.Writer, r io.Reader) *cdp {
	c := &cdp{w: w, waiting: map[int]chan cdpMessage{}}
	go c.read(bufio.NewReaderSize(r, 1<<16))
	return c
}

// read hands each reply to the call waiting on its id until the pipe ends,
// then fails every waiting and later call with the pipe's error. Events, and
// a reply whose caller gave up, are dropped.
func (c *cdp) read(r *bufio.Reader) {
	for {
		line, err := readNUL(r)
		if err != nil {
			c.mu.Lock()
			c.readErr = err
			for id, ch := range c.waiting {
				close(ch)
				delete(c.waiting, id)
			}
			c.mu.Unlock()
			return
		}
		var in cdpMessage
		if json.Unmarshal(line, &in) != nil || in.ID == 0 {
			continue
		}
		c.mu.Lock()
		ch, ok := c.waiting[in.ID]
		delete(c.waiting, in.ID)
		c.mu.Unlock()
		if ok {
			ch <- in
		}
	}
}

// maxCDPMessage bounds one message read from the browser.
const maxCDPMessage = 16 << 20

type cdpMessage struct {
	ID        int             `json:"id,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     json.RawMessage `json:"error,omitempty"`
}

// call sends one browser-level command (no session).
func (c *cdp) call(method string, params json.RawMessage) (json.RawMessage, error) {
	return c.callIn("", method, params)
}

// callIn sends one command, in session (a page's sessionId) or browser-level when session is empty,
// and returns its result, or an error once cdpCallTimeout passes with no reply. A browser that stops
// reading its pipe fails the write by the same deadline, where the writer can take one.
func (c *cdp) callIn(session, method string, params json.RawMessage) (json.RawMessage, error) {
	deadline := time.Now().Add(cdpCallTimeout.get())
	ch := make(chan cdpMessage, 1)
	c.wmu.Lock()
	c.next++
	id := c.next
	msg, err := json.Marshal(cdpMessage{ID: id, SessionID: session, Method: method, Params: params})
	if err != nil {
		c.wmu.Unlock()
		return nil, err
	}
	c.mu.Lock()
	if c.readErr != nil {
		err := c.readErr
		c.mu.Unlock()
		c.wmu.Unlock()
		return nil, err
	}
	c.waiting[id] = ch
	c.mu.Unlock()
	wd, canDeadline := c.w.(interface{ SetWriteDeadline(time.Time) error })
	if canDeadline {
		_ = wd.SetWriteDeadline(deadline)
	}
	_, err = c.w.Write(append(msg, 0))
	if canDeadline {
		_ = wd.SetWriteDeadline(time.Time{})
	}
	c.wmu.Unlock()
	if err != nil {
		c.forget(id)
		return nil, err
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case in, ok := <-ch:
		if !ok {
			c.mu.Lock()
			defer c.mu.Unlock()
			return nil, c.readErr
		}
		if len(in.Error) > 0 {
			return nil, fmt.Errorf("%s: %s", method, in.Error)
		}
		return in.Result, nil
	case <-timer.C:
		c.forget(id)
		return nil, fmt.Errorf("%s: the browser did not answer within %s", method, cdpCallTimeout.get())
	}
}

// forget drops the call waiting on id; a reply that comes later is dropped too.
func (c *cdp) forget(id int) {
	c.mu.Lock()
	delete(c.waiting, id)
	c.mu.Unlock()
}

func readNUL(r *bufio.Reader) ([]byte, error) {
	var out []byte
	for {
		chunk, err := r.ReadSlice(0)
		out = append(out, chunk...)
		if len(out) > maxCDPMessage {
			return nil, errors.New("devtools message too large")
		}
		if err == nil {
			return out[:len(out)-1], nil
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

// ctlRequest is one line on a control socket: a CDP command, browser-level unless the socket takes sessions.
type ctlRequest struct {
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
}

type ctlReply struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// serveCtl answers ctlRequests on sock (mode 0600, inside a 0700 directory)
// until the listener closes. The agent's socket also takes session-level
// commands (a sessionId from Target.attachToTarget with flatten), so an agent
// automates its pages here and never over a port (#2970); the person's stays
// browser-level.
func serveCtl(ln net.Listener, c *cdp, sessions bool) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(ctlServerDeadline()))
			var req ctlRequest
			if err := json.NewDecoder(io.LimitReader(conn, 1<<20)).Decode(&req); err != nil {
				return
			}
			if req.SessionID != "" && !sessions {
				_ = json.NewEncoder(conn).Encode(ctlReply{Error: "this control socket takes browser-level commands only"})
				return
			}
			res, err := c.callIn(req.SessionID, req.Method, req.Params)
			rep := ctlReply{Result: res}
			if err != nil {
				rep.Error = err.Error()
			}
			_ = json.NewEncoder(conn).Encode(rep)
		}()
	}
}

func listenCtl(sock string) (net.Listener, error) {
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// ctlCall sends one browser-level command to the control socket at sock.
func ctlCall(sock, method string, params json.RawMessage) (json.RawMessage, error) {
	return ctlCallIn(sock, "", method, params)
}

// ctlCallIn sends one command to the control socket at sock, in session when it is not empty.
func ctlCallIn(sock, session, method string, params json.RawMessage) (json.RawMessage, error) {
	conn, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("the browser is not running: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(ctlClientDeadline()))
	if err := json.NewEncoder(conn).Encode(ctlRequest{Method: method, Params: params, SessionID: session}); err != nil {
		return nil, err
	}
	var rep ctlReply
	if err := json.NewDecoder(io.LimitReader(conn, maxCDPMessage)).Decode(&rep); err != nil {
		return nil, err
	}
	if rep.Error != "" {
		return nil, errors.New(rep.Error)
	}
	return rep.Result, nil
}

// cmdCDP sends one browser-level command to the person's browser (as the
// person) or, with --agent, to the agent's (as the agent), and prints the result.
// --session ID, only with --agent, sends it in that page session.
func cmdCDP(args []string, out io.Writer) error {
	agent, session, args, err := cdpArgs(args)
	if err != nil {
		return err
	}
	sock := ctlSock
	if agent {
		if err := checkAgentUID(); err != nil {
			return err
		}
		sock = agentCtlSock()
	} else if err := checkPerson(); err != nil {
		return err
	}
	var params json.RawMessage
	if len(args) == 2 {
		if !json.Valid([]byte(args[1])) {
			return errors.New("PARAMS must be JSON")
		}
		params = json.RawMessage(args[1])
	}
	res, err := ctlCallIn(sock, session, args[0], params)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s\n", res)
	return err
}

// cdpArgs splits cmdCDP's arguments: --agent, then --session ID (only after
// --agent), then METHOD and an optional PARAMS-JSON.
func cdpArgs(args []string) (agent bool, session string, rest []string, err error) {
	usage := errors.New("usage: cdp [--agent [--session ID]] METHOD [PARAMS-JSON]")
	if len(args) > 0 && args[0] == "--agent" {
		agent, args = true, args[1:]
		if len(args) > 0 && args[0] == "--session" {
			if len(args) < 2 || args[1] == "" {
				return false, "", nil, usage
			}
			session, args = args[1], args[2:]
		}
	} else if len(args) > 0 && args[0] == "--session" {
		return false, "", nil, errors.New("--session goes with --agent")
	}
	if len(args) < 1 || len(args) > 2 {
		return false, "", nil, usage
	}
	return agent, session, args, nil
}
