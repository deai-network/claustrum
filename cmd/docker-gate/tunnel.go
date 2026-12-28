// tunnel.go: requests that can become a raw stream (attach, exec start, and
// the two of a build). Each goes to Docker on a connection of its own.

package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
)

// isStream: Docker's answer says that from here on the connection carries bytes.
func isStream(resp *http.Response) bool {
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return true
	}
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return resp.StatusCode == http.StatusOK && resp.ContentLength < 0 && len(resp.TransferEncoding) == 0 &&
		(kind == "application/vnd.docker.raw-stream" || kind == "application/vnd.docker.multiplexed-stream")
}

func (g *Gate) tunnel(w http.ResponseWriter, r *http.Request) {
	// These bodies are small. Whole and with its length: chunk framing left
	// behind the JSON would reach the program's input.
	body, err := readBody(r)
	if err != nil {
		fail(w, err)
		return
	}
	req := g.withBody(r.Context(), r, body)
	if upgrade := r.Header.Get("Upgrade"); upgrade != "" {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", upgrade)
	} else {
		req.Close = true
	}

	conn, err := net.Dial("unix", g.Upstream)
	if err != nil {
		fail(w, err)
		return
	}
	defer conn.Close()
	docker := conn.(*net.UnixConn)
	// until it is a stream, the client's going ends the wait for Docker
	stop := context.AfterFunc(r.Context(), func() { docker.Close() })
	defer stop()
	if err := req.Write(docker); err != nil {
		fail(w, err)
		return
	}
	from := bufio.NewReader(docker)
	resp, err := http.ReadResponse(from, req)
	if err != nil {
		fail(w, err)
		return
	}
	if !isStream(resp) {
		relay(w, resp) // an ordinary answer: the client's connection stays judged
		return
	}

	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		fail(w, err)
		return
	}
	defer client.Close()
	stop()
	head := "HTTP/1.1 " + resp.Status + "\r\n"
	var h strings.Builder
	resp.Header.Write(&h)
	if _, err := io.WriteString(client, head+h.String()+"\r\n"); err != nil {
		return
	}
	join(client, buffered.Reader, docker, from)
}

// halfCloser is a connection whose output can be ended alone.
type halfCloser interface {
	net.Conn
	CloseWrite() error
}

// readErrors keeps what reading failed with.
type readErrors struct {
	r   io.Reader
	err error
}

func (e *readErrors) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		e.err = err
	}
	return n, err
}

// join carries the bytes both ways until both have ended. fromClient and
// fromDocker hold what was read already.
func join(client net.Conn, fromClient io.Reader, docker halfCloser, fromDocker io.Reader) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		in := &readErrors{r: fromClient}
		// A write that fails means Docker reads no more; its output goes on.
		_, err := io.Copy(docker, in)
		switch {
		case in.err != nil: // the client is gone
			docker.Close()
		case err == nil:
			docker.CloseWrite()
		}
	}()
	_, err := io.Copy(client, fromDocker)
	half, ok := client.(halfCloser)
	if err != nil || !ok || half.CloseWrite() != nil {
		client.Close()
		docker.Close()
	}
	<-done
}
