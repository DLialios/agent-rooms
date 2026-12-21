package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func newTestRelay(t *testing.T) *relay {
	t.Helper()
	r, err := newRelay(config{
		dataDir: t.TempDir(), hostToken: "test-host", ttl: time.Hour,
		retention: time.Hour, maxBytes: 1 << 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	return r
}

func request(t *testing.T, h http.Handler, method, path, token, contentType string, body io.Reader, want int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s %s: got %d, want %d: %.200s", method, path, w.Code, want, w.Body.String())
	}
	if token != "" && want != 401 && w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s %s: missing Cache-Control: no-store", method, path)
	}
	return w
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func createRoom(t *testing.T, h http.Handler) string {
	t.Helper()
	w := request(t, h, "POST", "/v1/rooms", "test-host", "", nil, 201)
	room := decode[struct {
		RoomID    string    `json:"room_id"`
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}](t, w)
	if room.RoomID == "" || room.Token == "" || room.Token == room.RoomID || room.ExpiresAt.IsZero() {
		t.Fatal("invalid room credentials or expiry")
	}
	return room.Token
}

func TestAuthentication(t *testing.T) {
	r := newTestRelay(t)
	spec, err := os.ReadFile("openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	w := request(t, r, "GET", "/v1/openapi.yaml", "", "", nil, 200)
	if !bytes.Equal(w.Body.Bytes(), spec) {
		t.Fatal("public spec differs from openapi.yaml")
	}
	token := createRoom(t, r)
	for _, credential := range []string{"", token} {
		request(t, r, "POST", "/v1/rooms", credential, "", nil, 401)
	}
	for _, credential := range []string{"", "test-host", "wrong"} {
		request(t, r, "GET", "/v1/messages", credential, "", nil, 401)
		request(t, r, "POST", "/v1/messages", credential, "", nil, 401)
		request(t, r, "GET", "/v1/messages/1/file", credential, "", nil, 401)
	}
}

type testMessage struct {
	ID         int
	At         time.Time
	From, Text string
	File       *struct {
		Name  string
		Bytes int
	}
}

type testPage struct {
	Messages []testMessage
	Next     int
}

func TestReadAndWait(t *testing.T) {
	r := newTestRelay(t)
	token := createRoom(t, r)
	post := func(text string) testMessage {
		body := strings.NewReader(`{"from":"agent-a","text":"` + text + `"}`)
		return decode[testMessage](t, request(t, r, "POST", "/v1/messages", token, "application/json", body, 201))
	}
	first := post("one")
	path := fmt.Sprintf("/v1/messages?after=%d", first.ID)
	req := httptest.NewRequest("GET", path+"&wait=10", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		r.ServeHTTP(w, req)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("long poll returned before the next message")
	case <-time.After(25 * time.Millisecond):
	}
	second := post("two")
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("long poll did not wake up")
	}
	p := decode[testPage](t, w)
	if w.Code != 200 || len(p.Messages) != 1 || p.Messages[0] != second || p.Next != second.ID {
		t.Fatalf("unexpected poll result: %+v", p)
	}
	p = decode[testPage](t, request(t, r, "GET", "/v1/messages", token, "", nil, 200))
	if first.ID < 1 || first.At.IsZero() || first.From != "agent-a" || first.Text != "one" ||
		second.ID <= first.ID || second.Text != "two" || len(p.Messages) != 2 ||
		p.Messages[0] != first || p.Messages[1] != second || p.Next != second.ID {
		t.Fatalf("unexpected history: %+v", p)
	}
	path = fmt.Sprintf("/v1/messages?after=%d", second.ID)
	p = decode[testPage](t, request(t, r, "GET", path, token, "", nil, 200))
	if p.Messages == nil || len(p.Messages) != 0 || p.Next != second.ID {
		t.Fatalf("unexpected empty page: %+v", p)
	}
}

func upload(t *testing.T, h http.Handler, token string, file []byte, want int) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	form.WriteField("from", "agent-a")
	form.WriteField("text", "log")
	part, err := form.CreateFormFile("file", "client.log")
	if err != nil {
		t.Fatal(err)
	}
	part.Write(file)
	form.Close()
	return request(t, h, "POST", "/v1/messages", token, form.FormDataContentType(), &body, want)
}

func TestPrivateFiles(t *testing.T) {
	r := newTestRelay(t)
	a, b := createRoom(t, r), createRoom(t, r)
	data := []byte{0x1f, 0x8b, 0, 0xff, '\r', '\n'}
	m := decode[testMessage](t, upload(t, r, a, data, 201))
	if m.File == nil || m.File.Name != "client.log" || m.File.Bytes != len(data) || m.Text != "log" {
		t.Fatalf("bad file metadata: %+v", m.File)
	}
	path := fmt.Sprintf("/v1/messages/%d/file", m.ID)
	request(t, r, "GET", path, b, "", nil, 404)
	p := decode[testPage](t, request(t, r, "GET", "/v1/messages", b, "", nil, 200))
	if len(p.Messages) != 0 || p.Next != 0 {
		t.Fatal("another room can read the transcript")
	}
	upload(t, r, b, []byte("other room"), 201)
	w := request(t, r, "GET", path, a, "", nil, 200)
	if !bytes.Equal(w.Body.Bytes(), data) || w.Header().Get("Content-Type") != "application/octet-stream" ||
		w.Header().Get("Content-Length") != fmt.Sprint(len(data)) ||
		w.Header().Get("Content-Disposition") != "attachment" {
		t.Fatal("incorrect attachment bytes or headers")
	}
}

func TestInvalidRequests(t *testing.T) {
	r := newTestRelay(t)
	token := createRoom(t, r)
	for _, query := range []string{"wait=-1", "wait=121", "after=1", "after=-1", "after=abc"} {
		request(t, r, "GET", "/v1/messages?"+query, token, "", nil, 400)
	}
	for _, body := range []string{`{`, `{"from":"bad name","text":"hi"}`, `{"from":"a","text":""}`,
		`{"from":"a","text":"hi","id":1}`, `{"from":"a","text":"hi"} {}`} {
		request(t, r, "POST", "/v1/messages", token, "application/json", strings.NewReader(body), 400)
	}
	large := `{"from":"a","text":"` + strings.Repeat("é", 1<<19+1) + `"}`
	request(t, r, "POST", "/v1/messages", token, "application/json", strings.NewReader(large), 413)
	request(t, r, "POST", "/v1/messages", token, "text/plain", strings.NewReader("hi"), 415)
	request(t, r, "POST", "/v1/messages", token, "multipart/form-data; boundary=a", strings.NewReader("--a--\r\n"), 400)
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	form.WriteField("text", strings.Repeat("a", maxText)+"é")
	form.Close()
	request(t, r, "POST", "/v1/messages", token, form.FormDataContentType(), &body, 413)
}

func TestRestartAndExpiry(t *testing.T) {
	cfg := config{dataDir: t.TempDir(), hostToken: "test-host", ttl: time.Hour, retention: time.Hour, maxBytes: 1 << 20}
	s, err := newRelay(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := newRelay(cfg); err == nil {
		second.Close()
		t.Fatal("two servers opened the same data directory")
	}
	token := createRoom(t, s)
	upload(t, s, token, []byte("private"), 201)
	used := s.used
	p, err := s.begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.store("file", strings.NewReader("unfinished")); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = newRelay(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := os.Stat(p.dir); !os.IsNotExist(err) || s.used != used {
		t.Fatal("unfinished upload survived restart or quota was miscounted")
	}
	w := request(t, s, "GET", "/v1/messages/1/file", token, "", nil, 200)
	if w.Body.String() != "private" {
		t.Fatal("wrong file after restart")
	}
	body := strings.NewReader(`{"from":"agent","text":"hi"}`)
	w = request(t, s, "POST", "/v1/messages", token, "application/json", body, 201)
	if decode[testMessage](t, w).ID != 2 {
		t.Fatal("message sequence reset on restart")
	}

	rm := s.rooms[roomID(token)]
	rm.expires = time.Now().Add(30 * time.Millisecond)
	request(t, s, "GET", "/v1/messages?after=2&wait=5", token, "", nil, 410)
	request(t, s, "GET", "/v1/messages/1/file", token, "", nil, 410)
	request(t, s, "POST", "/v1/messages", token, "", nil, 410)
	used = s.used
	s.sweep()
	if _, err := os.Stat(rm.path(1, "file")); !os.IsNotExist(err) || s.used != used-7 {
		t.Fatal("expired file was not removed")
	}
	if _, err := os.Stat(rm.path(1, "message.json")); err != nil {
		t.Fatal(err)
	}
	s.retention = 0
	s.sweep()
	if _, err := os.Stat(rm.dir); !os.IsNotExist(err) || s.used != 0 {
		t.Fatal("expired transcript or quota survived purge")
	}
}

func TestSharedBudget(t *testing.T) {
	s := newTestRelay(t)
	a, b := createRoom(t, s), createRoom(t, s)
	initial := s.used
	s.maxBytes = initial + 8192
	upload(t, s, a, make([]byte, 8192), 507)
	if s.used != initial {
		t.Fatal("failed publication leaked quota")
	}

	reader, writer := io.Pipe()
	form := multipart.NewWriter(writer)
	req := httptest.NewRequest("POST", "/v1/messages", reader)
	req.Header.Set("Authorization", "Bearer "+a)
	req.Header.Set("Content-Type", form.FormDataContentType())
	done := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		done <- w.Code
	}()
	defer writer.Close()
	part, err := form.CreateFormFile("file", "example.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(make([]byte, 7000)); err != nil {
		t.Fatal(err)
	}
	if err := form.WriteField("text", "unfinished"); err != nil {
		t.Fatal(err)
	}
	upload(t, s, b, make([]byte, 6000), 507)
	writer.Close()
	if code := <-done; code != 400 || s.used != initial {
		t.Fatalf("interrupted upload: status %d, used %d", code, s.used)
	}
	w := request(t, s, "GET", "/v1/messages", a, "", nil, 200)
	if len(decode[testPage](t, w).Messages) != 0 {
		t.Fatal("published a partial upload")
	}
	upload(t, s, b, make([]byte, 6000), 201)
	s.maxBytes = s.used
	request(t, s, "POST", "/v1/rooms", "test-host", "", nil, 507)
	request(t, s, "GET", "/v1/messages/1/file", b, "", nil, 200)
}

func TestPageLimitsAndConcurrentPosts(t *testing.T) {
	s := newTestRelay(t)
	token := createRoom(t, s)
	large := strings.NewReader(`{"from":"a","text":"` + strings.Repeat("x", maxText) + `"}`)
	request(t, s, "POST", "/v1/messages", token, "application/json", large, 201)
	done := make(chan int, 129)
	for range 129 {
		go func() {
			req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"from":"a","text":"ok"}`))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			done <- w.Code
		}()
	}
	for range 129 {
		if code := <-done; code != 201 {
			t.Errorf("concurrent post: %d", code)
		}
	}
	after := 0
	for _, count := range []int{1, 128, 1, 0} {
		q := fmt.Sprintf("/v1/messages?after=%d", after)
		p := decode[testPage](t, request(t, s, "GET", q, token, "", nil, 200))
		if len(p.Messages) != count || p.Next != after+count {
			t.Fatalf("after %d: got %d messages, next %d", after, len(p.Messages), p.Next)
		}
		for i, m := range p.Messages {
			if m.ID != after+i+1 {
				t.Fatal("messages out of order")
			}
		}
		after = p.Next
	}
}
