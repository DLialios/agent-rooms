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
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func start(t *testing.T, dir string) *relay {
	t.Helper()
	s, err := newRelay(dir, "test-host")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.lock.Close() })
	return s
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

type testRoom struct {
	ID    string `json:"room_id"`
	Token string `json:"token"`
}

func createRoom(t *testing.T, s *relay) testRoom {
	t.Helper()
	room := decode[testRoom](t, request(t, s, "POST", "/v1/rooms", "test-host", "", nil, 201))
	if room.ID == "" || room.Token == "" || strings.Contains(room.ID, room.Token) {
		t.Fatalf("invalid room: %+v", room)
	}
	return room
}

type page struct {
	Messages []message
	Next     int
}

func read(t *testing.T, s *relay, token, query string) page {
	t.Helper()
	return decode[page](t, request(t, s, "GET", "/v1/messages?"+query, token, "", nil, 200))
}

// post sends a form with the given fields, plus a file unless it is nil.
func post(t *testing.T, s *relay, token string, file []byte, want int, fields ...string) message {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for i := 0; i < len(fields); i += 2 {
		form.WriteField(fields[i], fields[i+1])
	}
	if file != nil {
		part, err := form.CreateFormFile("file", "client.log")
		if err != nil {
			t.Fatal(err)
		}
		part.Write(file)
	}
	form.Close()
	w := request(t, s, "POST", "/v1/messages", token, form.FormDataContentType(), &body, want)
	if want != 201 {
		return message{}
	}
	return decode[message](t, w)
}

func pendingUploads(t *testing.T, s *relay) int {
	t.Helper()
	entries, err := os.ReadDir(s.pending)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestAuthentication(t *testing.T) {
	s := start(t, t.TempDir())
	request(t, s, "GET", "/", "", "", nil, 200)
	room := createRoom(t, s)
	for _, token := range []string{"", "wrong", room.Token} {
		request(t, s, "POST", "/v1/rooms", token, "", nil, 401)
	}
	for _, token := range []string{"", "wrong", "test-host", room.ID} {
		request(t, s, "GET", "/v1/messages", token, "", nil, 401)
		request(t, s, "POST", "/v1/messages", token, "", nil, 401)
		request(t, s, "GET", "/v1/messages/1/file", token, "", nil, 401)
	}
	if _, err := newRelay(t.TempDir(), ""); err == nil {
		t.Fatal("started without a host token")
	}
}

func TestReadAndWait(t *testing.T) {
	s := start(t, t.TempDir())
	token := createRoom(t, s).Token
	if p := read(t, s, token, "after=0&wait=0"); p.Messages == nil || len(p.Messages) != 0 || p.Next != 0 {
		t.Fatalf("unexpected empty page: %+v", p)
	}
	text := "it's \"quoted\"\n<&> é\n"
	first := post(t, s, token, nil, 201, "from", "agent-a", "text", text)
	if first.ID != 1 || first.At.IsZero() || first.From != "agent-a" || first.Text != text || first.File != nil {
		t.Fatalf("unexpected message: %+v", first)
	}
	done := make(chan page)
	go func() { done <- read(t, s, token, "after=1&wait=10") }()
	select {
	case <-done:
		t.Fatal("read returned before the next message")
	case <-time.After(25 * time.Millisecond):
	}
	second := post(t, s, token, nil, 201, "from", "agent-b", "text", "two")
	select {
	case p := <-done:
		if len(p.Messages) != 1 || p.Messages[0] != second || p.Next != 2 {
			t.Fatalf("unexpected page: %+v", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read did not wake up")
	}
	if p := read(t, s, token, ""); len(p.Messages) != 2 || p.Messages[0] != first || p.Messages[1] != second {
		t.Fatalf("unexpected history: %+v", p)
	}
}

func TestFiles(t *testing.T) {
	s := start(t, t.TempDir())
	a, b := createRoom(t, s).Token, createRoom(t, s).Token
	data := []byte{0x1f, 0x8b, 0, 0xff, '\r', '\n'}
	m := post(t, s, a, data, 201, "from", "agent-a", "text", "log")
	if m.File == nil || *m.File != (attachment{"client.log", int64(len(data))}) {
		t.Fatalf("unexpected file: %+v", m.File)
	}
	w := request(t, s, "GET", "/v1/messages/1/file", a, "", nil, 200)
	if !bytes.Equal(w.Body.Bytes(), data) || w.Header().Get("Content-Type") != "application/octet-stream" ||
		w.Header().Get("Content-Disposition") != "attachment" {
		t.Fatal("incorrect file or headers")
	}
	post(t, s, a, nil, 201, "from", "agent-a", "text", "no file")
	for _, id := range []string{"0", "2", "3", "x", "%2e%2e"} {
		request(t, s, "GET", "/v1/messages/"+id+"/file", a, "", nil, 404)
	}
	request(t, s, "GET", "/v1/messages/1/file", b, "", nil, 404)
	if p := read(t, s, b, ""); len(p.Messages) != 0 {
		t.Fatal("another room can read the messages")
	}
}

func TestInvalidRequests(t *testing.T) {
	s := start(t, t.TempDir())
	token := createRoom(t, s).Token
	for _, query := range []string{"wait=-1", "wait=", "after=1", "after=-1", "after=abc"} {
		request(t, s, "GET", "/v1/messages?"+query, token, "", nil, 400)
	}
	form := "multipart/form-data; boundary=a"
	for _, body := range []string{"", "--a--\r\n", "--a\r\nContent-Disposition: form-data; name=file; filename=x\r\n\r\ncut off"} {
		request(t, s, "POST", "/v1/messages", token, form, strings.NewReader(body), 400)
	}
	request(t, s, "POST", "/v1/messages", token, "application/json", strings.NewReader(`{"from":"a","text":"hi"}`), 400)
	post(t, s, token, nil, 400, "from", "bad name", "text", "hi")
	post(t, s, token, nil, 400, "from", "a", "text", "")
	post(t, s, token, nil, 400, "from", "a", "text", "\xff")
	post(t, s, token, nil, 413, "from", "a", "text", strings.Repeat("a", maxText+1))
	post(t, s, token, nil, 400, "from", "a", "from", "b", "text", "hi")
	post(t, s, token, nil, 400, "from", "a", "text", "hi", "extra", "x")
	post(t, s, token, []byte("x"), 400, "from", "a")
	if p := read(t, s, token, ""); len(p.Messages) != 0 || pendingUploads(t, s) != 0 {
		t.Fatal("a rejected message left something behind")
	}
}

func TestRestartAndDelete(t *testing.T) {
	dir := t.TempDir()
	s := start(t, dir)
	if _, err := newRelay(dir, "test-host"); err == nil {
		t.Fatal("two servers opened the same data directory")
	}
	room, other := createRoom(t, s), createRoom(t, s)
	post(t, s, room.Token, []byte("private"), 201, "from", "a", "text", "log")
	if err := os.Mkdir(filepath.Join(s.pending, "unfinished"), 0700); err != nil {
		t.Fatal(err)
	}
	s.lock.Close()

	s = start(t, dir)
	if pendingUploads(t, s) != 0 {
		t.Fatal("unfinished upload survived a restart")
	}
	if w := request(t, s, "GET", "/v1/messages/1/file", room.Token, "", nil, 200); w.Body.String() != "private" {
		t.Fatal("wrong file after a restart")
	}
	if m := post(t, s, room.Token, nil, 201, "from", "a", "text", "hi"); m.ID != 2 {
		t.Fatalf("message id after a restart: got %d, want 2", m.ID)
	}

	if err := os.RemoveAll(filepath.Join(dir, room.ID)); err != nil {
		t.Fatal(err)
	}
	request(t, s, "GET", "/v1/messages", room.Token, "", nil, 401)
	request(t, s, "GET", "/v1/messages", other.Token, "", nil, 200)
}

func TestFullDisk(t *testing.T) {
	s := start(t, t.TempDir())
	token := createRoom(t, s).Token
	post(t, s, token, []byte("before"), 201, "from", "a", "text", "log")
	defer func(old uint64) { minFree = old }(minFree)
	minFree = 101
	post(t, s, token, []byte("after"), 507, "from", "a", "text", "log")
	post(t, s, token, nil, 507, "from", "a", "text", "hi")
	if p := read(t, s, token, ""); len(p.Messages) != 1 || pendingUploads(t, s) != 0 {
		t.Fatal("a refused message left something behind")
	}
	request(t, s, "GET", "/v1/messages/1/file", token, "", nil, 200)
}

func TestPagesAndConcurrentPosts(t *testing.T) {
	s := start(t, t.TempDir())
	token := createRoom(t, s).Token
	post(t, s, token, nil, 201, "from", "a", "text", strings.Repeat("x", maxText))
	const posts = 100
	var wg sync.WaitGroup
	for range posts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			post(t, s, token, nil, 201, "from", "a", "text", strings.Repeat("y", 1000))
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	after, pages := 0, 0
	for after < posts+1 {
		w := request(t, s, "GET", fmt.Sprintf("/v1/messages?after=%d", after), token, "", nil, 200)
		p := decode[page](t, w)
		if len(p.Messages) == 0 || p.Next != after+len(p.Messages) || len(p.Messages) > 1 && w.Body.Len() > pageBytes+100 {
			t.Fatalf("after %d: %d messages in %d bytes, next %d", after, len(p.Messages), w.Body.Len(), p.Next)
		}
		for i, m := range p.Messages {
			if m.ID != after+i+1 {
				t.Fatal("messages out of order")
			}
		}
		after = p.Next
		pages++
	}
	if pages < 5 {
		t.Fatalf("got %d pages, want several", pages)
	}
}
