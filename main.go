// Agent Rooms is a small HTTP relay that lets coding agents share messages and files.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// Limits. guide.md tells agents about maxText and maxFile, so change them together.
const (
	maxText   = 32 << 20 // bytes of text in a message
	maxFile   = 8 << 30  // bytes in an attached file
	pageBytes = 24 << 10 // bytes of messages per read, small enough for agents to see in full
)

// minFree is the percentage of the disk that uploads must leave free.
var minFree uint64 = 10

//go:embed guide.md
var guide []byte

// The data directory holds one directory per room, named by roomID. Each message
// is a numbered directory in its room with a message.json and an optional file.
type relay struct {
	*http.ServeMux
	dataDir, pending, hostToken string
	lock                        *os.File
	mu                          sync.Mutex
	rooms                       map[string]*room
}

type room struct {
	dir     string
	mu      sync.Mutex
	last    int           // id of the newest message
	changed chan struct{} // closed when a message arrives
}

type message struct {
	ID   int         `json:"id"`
	At   time.Time   `json:"at"`
	From string      `json:"from"`
	Text string      `json:"text"`
	File *attachment `json:"file,omitempty"`
}

type attachment struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "HTTP listen address")
	dataDir := flag.String("data", "data", "private data directory")
	flag.Parse()
	s, err := newRelay(*dataDir, os.Getenv("AGENT_ROOMS_HOST_TOKEN"))
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("listening on %s", *listen)
	log.Fatal(http.ListenAndServe(*listen, s))
}

func newRelay(dataDir, hostToken string) (*relay, error) {
	if hostToken == "" {
		return nil, errors.New("set AGENT_ROOMS_HOST_TOKEN to a private token")
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, err
	}
	lock, err := os.Open(dataDir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("lock data directory: %w", err)
	}
	// Uploads are staged here. Anything left over was interrupted.
	pending := filepath.Join(dataDir, "pending")
	if err := errors.Join(os.RemoveAll(pending), os.Mkdir(pending, 0700)); err != nil {
		lock.Close()
		return nil, err
	}
	s := &relay{
		ServeMux: http.NewServeMux(), dataDir: dataDir, pending: pending,
		hostToken: hostToken, lock: lock, rooms: make(map[string]*room),
	}
	s.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(guide)
	})
	s.Handle("POST /v1/rooms", operation(s.create))
	s.Handle("GET /v1/messages", s.authorize(s.read))
	s.Handle("POST /v1/messages", s.authorize(s.post))
	s.Handle("GET /v1/messages/{id}/file", s.authorize(s.download))
	return s, nil
}

// status is an error that becomes the HTTP response code.
type status int

func (code status) Error() string { return http.StatusText(int(code)) }

type operation func(http.ResponseWriter, *http.Request) error

func (op operation) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	err := op(w, r)
	if err == nil {
		return
	}
	code, ok := err.(status)
	switch {
	case ok:
	case errors.Is(err, io.ErrUnexpectedEOF):
		code = 400
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		code = 507
	default:
		log.Print(err)
		code = 500
	}
	if code == 401 {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	http.Error(w, code.Error(), int(code))
}

func reply(w http.ResponseWriter, code int, body any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(body) // This only fails if the client has gone.
	return nil
}

func bearer(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return token
}

// roomID hashes the token so that the disk never holds a usable one.
func roomID(token string) string {
	return fmt.Sprintf("room_%x", sha256.Sum256([]byte(token)))
}

func (s *relay) create(w http.ResponseWriter, r *http.Request) error {
	if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.hostToken)) != 1 {
		return status(401)
	}
	token := rand.Text()
	id := roomID(token)
	if err := os.Mkdir(filepath.Join(s.dataDir, id), 0700); err != nil {
		return err
	}
	if err := syncDir(s.dataDir); err != nil {
		return err
	}
	return reply(w, 201, map[string]string{"room_id": id, "token": token})
}

func (s *relay) authorize(next func(http.ResponseWriter, *http.Request, *room) error) operation {
	return func(w http.ResponseWriter, r *http.Request) error {
		rm, err := s.room(roomID(bearer(r)))
		if err != nil {
			return err
		}
		return next(w, r, rm)
	}
}

// room finds a room on disk, so deleting its directory is enough to remove it.
func (s *relay) room(id string) (*room, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Join(s.dataDir, id)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		delete(s.rooms, id)
		return nil, status(401)
	}
	if rm := s.rooms[id]; rm != nil {
		return rm, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	rm := &room{dir: dir, changed: make(chan struct{})}
	for _, entry := range entries {
		if id, err := strconv.Atoi(entry.Name()); err == nil {
			rm.last = max(rm.last, id)
		}
	}
	s.rooms[id] = rm
	return rm, nil
}

func (rm *room) path(id int, name string) string {
	return filepath.Join(rm.dir, strconv.Itoa(id), name)
}

// number reads an optional query parameter.
func number(r *http.Request, key string) (int, error) {
	q := r.URL.Query()
	if !q.Has(key) {
		return 0, nil
	}
	n, err := strconv.Atoi(q.Get(key))
	if err != nil || n < 0 {
		return 0, status(400)
	}
	return n, nil
}

func (s *relay) read(w http.ResponseWriter, r *http.Request, rm *room) error {
	after, err := number(r, "after")
	if err != nil {
		return err
	}
	wait, err := number(r, "wait")
	if err != nil {
		return err
	}
	rm.mu.Lock()
	last, changed := rm.last, rm.changed
	rm.mu.Unlock()
	if after > last {
		return status(400)
	}
	if after == last && wait > 0 {
		select {
		case <-changed:
			last++
		case <-time.After(time.Duration(wait) * time.Second):
		case <-r.Context().Done():
			return nil
		}
	}
	messages, size := []json.RawMessage{}, 0
	for id := after + 1; id <= last; id++ {
		data, err := os.ReadFile(rm.path(id, "message.json"))
		if err != nil {
			return err
		}
		size += len(data)
		if size > pageBytes && len(messages) > 0 {
			break
		}
		messages = append(messages, data)
	}
	return reply(w, 200, map[string]any{"messages": messages, "next": after + len(messages)})
}

func (s *relay) post(w http.ResponseWriter, r *http.Request, rm *room) error {
	dir, err := os.MkdirTemp(s.pending, "")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir) // This does nothing once the message is published.
	m, err := parse(r, dir)
	if err != nil {
		return err
	}
	if err := rm.publish(dir, &m); err != nil {
		return err
	}
	return reply(w, 201, m)
}

var validName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// parse reads a multipart form, saving any file in dir.
func parse(r *http.Request, dir string) (message, error) {
	var m message
	form, err := r.MultipartReader()
	if err != nil {
		return m, status(400)
	}
	for {
		part, err := form.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return m, status(400)
		}
		name, filename := part.FormName(), part.FileName()
		switch {
		case name == "from" && filename == "" && m.From == "":
			m.From, err = readText(part)
		case name == "text" && filename == "" && m.Text == "":
			m.Text, err = readText(part)
		case name == "file" && filename != "" && len(filename) <= 255 && utf8.ValidString(filename) && m.File == nil:
			m.File = &attachment{Name: filename}
			m.File.Bytes, err = store(filepath.Join(dir, "file"), io.LimitReader(part, maxFile+1))
			if m.File.Bytes > maxFile {
				return m, status(413)
			}
		default:
			return m, status(400)
		}
		if err != nil {
			return m, err
		}
	}
	if !validName.MatchString(m.From) || m.Text == "" {
		return m, status(400)
	}
	return m, nil
}

func readText(src io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(src, maxText+1))
	if len(data) > maxText {
		return "", status(413)
	}
	if err != nil || !utf8.Valid(data) {
		return "", status(400)
	}
	return string(data), nil
}

// publish numbers the message and moves its directory into the room, so that
// readers see the text and file together or not at all.
func (rm *room) publish(dir string, m *message) error {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	m.ID, m.At = rm.last+1, time.Now().UTC()
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if _, err := store(filepath.Join(dir, "message.json"), bytes.NewReader(data)); err != nil {
		return err
	}
	if err := os.Rename(dir, rm.path(m.ID, "")); err != nil {
		return err
	}
	err = syncDir(rm.dir)
	rm.last = m.ID // The message is in the room now, even if the sync failed.
	close(rm.changed)
	rm.changed = make(chan struct{})
	return err
}

func (s *relay) download(w http.ResponseWriter, r *http.Request, rm *room) error {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		return status(404)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	http.ServeFile(w, r, rm.path(id, "file"))
	return nil
}

// store writes a new file and waits until it is safely on disk.
func store(path string, src io.Reader) (int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	n, err := io.Copy(diskWriter{f}, src)
	if err != nil {
		return n, err
	}
	return n, f.Sync()
}

// diskWriter refuses to fill the disk. It must not embed the file, because
// io.Copy would then write through ReadFrom and skip the check.
type diskWriter struct{ file *os.File }

func (w diskWriter) Write(data []byte) (int, error) {
	var disk syscall.Statfs_t
	if err := syscall.Fstatfs(int(w.file.Fd()), &disk); err != nil {
		return 0, err
	}
	if disk.Bavail*100 < disk.Blocks*minFree {
		return 0, status(507)
	}
	return w.file.Write(data)
}

// syncDir makes new names in a directory survive a power loss.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
