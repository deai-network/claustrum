package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const upgradeHead = " HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n"

// hijack sends one upgrading request, with early right behind it, and reads the
// head of the answer.
func (h *testGate) hijack(path, head, body, early string) (io.Reader, *http.Response, interface {
	io.WriteCloser
	CloseWrite() error
}) {
	h.t.Helper()
	c := h.dial()
	go io.WriteString(c, "POST "+path+head+"Content-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"+body+early)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
	if err != nil {
		h.t.Fatal(err)
	}
	return br, resp, c
}

func TestEndOfInputReachesTheContainer(t *testing.T) {
	for _, v := range prefixes {
		for _, head := range []string{upgradeHead, " HTTP/1.1\r\nHost: docker\r\n"} {
			h := newTestGate(t)
			h.container(true, fakeContainer{Name: "c", Status: "running"})
			h.f.Stream = func(s *fakeStream) {
				io.WriteString(s.Out, "hello;")
				b, _ := io.ReadAll(s.In)
				io.WriteString(s.Out, "got "+string(b))
			}
			out, resp, c := h.hijack(v+"/containers/c/attach?stream=1&stdin=1", head, "", "early,")
			if want := 101; head == upgradeHead && resp.StatusCode != want {
				t.Fatalf("status %d", resp.StatusCode)
			}
			first := make([]byte, 6)
			if _, err := io.ReadFull(out, first); err != nil || string(first) != "hello;" {
				t.Fatalf("%q %v", first, err)
			}
			io.WriteString(c, "late")
			c.CloseWrite()
			rest, err := io.ReadAll(out)
			if err != nil || string(rest) != "got early,late" {
				t.Errorf("%q %v", rest, err)
			}
		}
	}
}

func TestTheEndOfOutputLeavesTheInputOpen(t *testing.T) {
	h := newTestGate(t)
	h.container(true, fakeContainer{Name: "c", Status: "running"})
	got := make(chan string, 1)
	h.f.Stream = func(s *fakeStream) {
		io.WriteString(s.Out, "bye")
		s.CloseWrite()
		b, _ := io.ReadAll(s.In)
		got <- string(b)
	}
	out, _, c := h.hijack("/containers/c/attach", upgradeHead, "", "")
	if b, err := io.ReadAll(out); string(b) != "bye" || err != nil {
		t.Fatalf("%q %v", b, err)
	}
	io.WriteString(c, "still here")
	c.CloseWrite()
	select {
	case s := <-got:
		if s != "still here" {
			t.Errorf("%q", s)
		}
	case <-time.After(5 * time.Second):
		t.Error("the input never ended")
	}
}

func TestFiveMegabytesOfInputAndOutput(t *testing.T) {
	h := newTestGate(t)
	id := h.container(true, fakeContainer{Name: "c", Status: "running"})
	a := h.do("POST", "/containers/"+id+"/exec", `{}`)
	exec := strings.Split(a.body, `"`)[3]
	data := bytes.Repeat([]byte("0123456789abcdef\x00\r\n\xff"), 5<<20/20)
	out, resp, c := h.hijack("/v1.45/exec/"+exec+"/start", upgradeHead, `{"Detach":false,"Tty":false}`, "")
	if resp.StatusCode != 101 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	go func() { c.Write(data); c.CloseWrite() }()
	back, err := io.ReadAll(out)
	if err != nil || sha256.Sum256(back) != sha256.Sum256(data) {
		t.Errorf("%d of %d bytes, %v", len(back), len(data), err)
	}
}

func TestACreateAfterADetachedExecIsStillJudged(t *testing.T) {
	h := newTestGate(t)
	id := h.container(true, fakeContainer{Name: "c", Status: "running"})
	a := h.do("POST", "/containers/"+id+"/exec", `{}`)
	exec := strings.Split(a.body, `"`)[3]
	for _, head := range []string{" HTTP/1.1\r\nHost: d\r\n", upgradeHead} {
		c := h.dial()
		br := bufio.NewReader(c)
		send := func(path, head, body string) *http.Response {
			io.WriteString(c, "POST "+path+head+"Content-Type: application/json\r\nContent-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"+body)
			resp, err := http.ReadResponse(br, &http.Request{Method: "POST"})
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body = io.NopCloser(bytes.NewReader(b))
			return resp
		}
		if resp := send("/exec/"+exec+"/start", head, `{"Detach":true}`); resp.StatusCode != 200 {
			t.Fatalf("%d", resp.StatusCode)
		}
		resp := send("/containers/create", " HTTP/1.1\r\nHost: d\r\n", `{"HostConfig":{"Memory":8589934592}}`)
		b, _ := io.ReadAll(resp.Body)
		h.refused(answer{resp.StatusCode, string(b)}, "can go to containers")
	}
}

// Docker's server can speak HTTP/2 over an upgrade; through a tunnel nothing
// would be judged.
func TestOnlyStreamRoutesAreUpgraded(t *testing.T) {
	h := newTestGate(t)
	h.f.Handle("GET", "/_ping", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" || r.Header.Get("Http2-Settings") != "" {
			w.WriteHeader(599)
		}
	})
	a := h.raw("GET", "GET /_ping HTTP/1.1\r\nHost: d\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABk\r\n\r\n")
	if a.status != 200 {
		t.Errorf("the upgrade reached Docker: %d", a.status)
	}
	h.g.Builds = "count-not"
	h.f.Handle("POST", "/grpc", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "h2c" || r.Header.Get("Http2-Settings") != "" {
			w.WriteHeader(599)
		}
	})
	a = h.raw("POST", "POST /grpc HTTP/1.1\r\nHost: d\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABk\r\nContent-Length: 0\r\n\r\n")
	if a.status != 200 {
		t.Errorf("/grpc: %d", a.status)
	}
}

func TestTheHeadOfWaitArrivesBeforeItsBody(t *testing.T) {
	h := newTestGate(t)
	id := h.container(true, fakeContainer{Name: "c", Status: "running"})
	c := h.dial()
	io.WriteString(c, "POST /v1.45/containers/c/wait HTTP/1.1\r\nHost: d\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "POST"})
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(resp, err)
	}
	h.f.stop(id)
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "StatusCode") {
		t.Errorf("%q", b)
	}
}

type pattern struct{ left int }

func (p *pattern) Read(b []byte) (int, error) {
	if p.left == 0 {
		return 0, io.EOF
	}
	b = b[:min(len(b), p.left)]
	for i := range b {
		b[i] = 'x'
	}
	p.left -= len(b)
	return len(b), nil
}

func TestA200MBBodyIsStreamed(t *testing.T) {
	h := newTestGate(t)
	runtime.GC()
	var before, now runtime.MemStats
	runtime.ReadMemStats(&before)
	peak := uint64(0)
	h.f.Handle("POST", "/images/load", func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 64<<10)
		for i := 0; ; i++ {
			_, err := r.Body.Read(buf)
			if i%200 == 0 {
				runtime.ReadMemStats(&now)
				peak = max(peak, now.HeapAlloc)
			}
			if err != nil {
				break
			}
		}
	})
	const size = 200 << 20
	c := h.dial()
	go func() {
		io.WriteString(c, "POST /v1.45/images/load HTTP/1.1\r\nHost: d\r\nContent-Length: "+strconv.Itoa(size)+"\r\n\r\n")
		io.Copy(c, &pattern{size})
	}()
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "POST"})
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(resp, err)
	}
	if r := h.f.requestsTo("POST", "/images/load"); r[0].Len != size {
		t.Errorf("%d bytes arrived", r[0].Len)
	}
	if grown := int64(peak) - int64(before.HeapAlloc); grown > 20<<20 {
		t.Errorf("memory grew by %d MB", grown>>20)
	}
}

// Docker answers while the upload is still running (a build, a load).
func TestAnAnswerDuringAnUpload(t *testing.T) {
	h := newTestGate(t)
	h.f.Handle("POST", "/images/load", func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		rc.EnableFullDuplex()
		io.WriteString(w, "first\n")
		rc.Flush()
		b, _ := io.ReadAll(r.Body)
		io.WriteString(w, "got "+string(b))
	})
	c := h.dial()
	io.WriteString(c, "POST /images/load HTTP/1.1\r\nHost: d\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: "POST"})
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(resp.Body)
	if line, err := br.ReadString('\n'); line != "first\n" {
		t.Fatal(line, err)
	}
	io.WriteString(c, "3\r\ndef\r\n0\r\n\r\n")
	rest, err := io.ReadAll(br)
	if string(rest) != "got abcdef" {
		t.Errorf("%q %v", rest, err)
	}
}

func TestDockerAway(t *testing.T) {
	h := newTestGate(t)
	h.f.down()
	for _, r := range [][2]string{{"GET", "/_ping"}, {"POST", "/containers/x/start"}, {"POST", "/containers/x/attach"},
		{"POST", "/containers/create"}} {
		a := h.do(r[0], r[1], `{}`)
		if a.status != 502 || !strings.Contains(a.body, `"message":"optio: `) {
			t.Errorf("%v: %d %s", r, a.status, a.body)
		}
	}
}
