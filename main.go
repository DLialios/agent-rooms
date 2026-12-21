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
	"mime"
	"net/http"
	"net/url"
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

//go:embed openapi.yaml
var spec []byte

const (
	maxText       = 1 << 20
	maxFile       = 2 << 30
	pageBytes     = 256 << 10
	pendingPrefix = ".agent-rooms-pending-"
)

type config struct {
	dataDir, hostToken string
	ttl, retention     time.Duration
	maxBytes           int64
}

type relay struct {
	config
	*http.ServeMux
	root   *os.File
	mu     sync.Mutex
	rooms  map[string]*room
	diskMu sync.Mutex
	used   int64
}

type room struct {
	dir          string
	expires      time.Time
	last         int
	changed      chan struct{}
	filesRemoved bool
}

type attachment struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
}

type message struct {
	ID   int         `json:"id"`
	At   time.Time   `json:"at"`
	From string      `json:"from"`
	Text string      `json:"text"`
	File *attachment `json:"file,omitempty"`
}

func main() {
	var c config
	addr := flag.String("listen", "127.0.0.1:8080", "HTTP listen address")
	flag.StringVar(&c.dataDir, "data", "data", "private data directory")
	flag.DurationVar(&c.ttl, "ttl", 7*24*time.Hour, "lifetime of new rooms")
	flag.DurationVar(&c.retention, "retention", 30*24*time.Hour, "keep transcripts after expiry")
	flag.Int64Var(&c.maxBytes, "max-bytes", 32<<30, "shared storage limit in bytes")
	flag.Parse()
	c.hostToken = os.Getenv("AGENT_ROOMS_HOST_TOKEN")
	s, err := newRelay(c)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		for range time.Tick(time.Minute) {
			s.sweep()
		}
	}()
	server := http.Server{
		Addr: *addr, Handler: s, ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout: 2 * time.Minute, ReadTimeout: 2 * time.Hour, WriteTimeout: 2 * time.Hour,
	}
	log.Printf("listening on %s", *addr)
	log.Fatal(server.ListenAndServe())
}

func newRelay(c config) (*relay, error) {
	if c.hostToken == "" || strings.ContainsAny(c.hostToken, " \t\n\r") {
		return nil, errors.New("set AGENT_ROOMS_HOST_TOKEN to a private token without whitespace")
	}
	if c.ttl <= 0 || c.retention < 0 || c.maxBytes <= 0 {
		return nil, errors.New("invalid room lifetime, retention or storage limit")
	}
	if err := os.MkdirAll(c.dataDir, 0700); err != nil {
		return nil, err
	}
	root, err := os.Open(c.dataDir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(root.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		root.Close()
		return nil, fmt.Errorf("lock data directory: %w", err)
	}
	s := &relay{config: c, root: root, rooms: make(map[string]*room), ServeMux: http.NewServeMux()}
	if err := s.load(); err != nil {
		root.Close()
		return nil, err
	}
	s.sweep()
	s.HandleFunc("GET /v1/openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		w.Write(spec)
	})
	s.Handle("POST /v1/rooms", operation(s.create))
	s.Handle("GET /v1/messages", s.authorize(s.read))
	s.Handle("POST /v1/messages", s.authorize(s.post))
	s.Handle("GET /v1/messages/{id}/file", s.authorize(s.download))
	return s, nil
}

func (s *relay) Close() error { return s.root.Close() }

var roomDir = regexp.MustCompile(`^room_[0-9a-f]{64}$`)

func roomID(token string) string {
	return fmt.Sprintf("room_%x", sha256.Sum256([]byte(token)))
}

func (s *relay) load() error {
	entries, err := os.ReadDir(s.dataDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		dir := filepath.Join(s.dataDir, entry.Name())
		if entry.IsDir() && strings.HasPrefix(entry.Name(), pendingPrefix) {
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
			continue
		}
		if !entry.IsDir() || !roomDir.MatchString(entry.Name()) {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, "expires"))
		if err != nil {
			return err
		}
		expires, err := time.Parse(time.RFC3339Nano, string(data))
		if err != nil {
			return err
		}
		rm := &room{dir: dir, expires: expires, changed: make(chan struct{})}
		err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path != dir {
					id, err := strconv.Atoi(d.Name())
					if err != nil || id < 1 {
						return fmt.Errorf("invalid message directory %s", path)
					}
					rm.last = max(rm.last, id)
				}
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			s.used += info.Size()
			return nil
		})
		if err != nil {
			return err
		}
		s.rooms[entry.Name()] = rm
	}
	return nil
}

func (s *relay) sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for id, rm := range s.rooms {
		if now.Before(rm.expires) {
			continue
		}
		if !now.Before(rm.expires.Add(s.retention)) {
			trash := filepath.Join(s.dataDir, pendingPrefix+id)
			if err := os.Rename(rm.dir, trash); err != nil {
				log.Print(err)
				continue
			}
			delete(s.rooms, id)
			if err := s.remove(trash, false); err != nil {
				log.Print(err)
			}
		} else if !rm.filesRemoved {
			if err := s.remove(rm.dir, true); err != nil {
				log.Print(err)
				continue
			}
			rm.filesRemoved = true
		}
	}
}

func (s *relay) remove(dir string, filesOnly bool) error {
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || (filesOnly && d.Name() != "file") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		s.diskMu.Lock()
		s.used -= info.Size()
		s.diskMu.Unlock()
		return nil
	})
	if err != nil || filesOnly {
		return err
	}
	return os.RemoveAll(dir)
}

type status int

func (code status) Error() string { return http.StatusText(int(code)) }

type operation func(http.ResponseWriter, *http.Request) error

func (op operation) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	err := op(w, r)
	if err == nil {
		return
	}
	code, ok := err.(status)
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		code = 507
	} else if !ok {
		log.Print(err)
		code = 500
	}
	if code == 401 {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	http.Error(w, code.Error(), int(code))
}

// A directory rename publishes the message and its file together.
type pending struct {
	s   *relay
	dir string
}

func (s *relay) begin() (*pending, error) {
	dir, err := os.MkdirTemp(s.dataDir, pendingPrefix)
	if err != nil {
		return nil, err
	}
	return &pending{s, dir}, nil
}

func (p *pending) discard() {
	if p.dir != "" {
		if err := p.s.remove(p.dir, false); err != nil {
			log.Print(err)
		}
	}
}

func (p *pending) commit(dir string) error {
	if err := os.Rename(p.dir, dir); err != nil {
		return err
	}
	p.dir = ""
	return nil
}

type diskWriter struct {
	s    *relay
	file *os.File
}

func (w diskWriter) Write(data []byte) (int, error) {
	s := w.s
	s.diskMu.Lock()
	defer s.diskMu.Unlock()
	if int64(len(data)) > s.maxBytes-s.used {
		return 0, status(507)
	}
	var fs syscall.Statfs_t
	if err := syscall.Fstatfs(int(s.root.Fd()), &fs); err != nil {
		return 0, err
	}
	reserve := (fs.Blocks + 9) / 10
	if fs.Bavail <= reserve || uint64(len(data)) > (fs.Bavail-reserve)*uint64(fs.Bsize) {
		return 0, status(507)
	}
	n, err := w.file.Write(data)
	s.used += int64(n)
	return n, err
}

func (p *pending) store(name string, src io.Reader) (int64, error) {
	f, err := os.OpenFile(filepath.Join(p.dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(diskWriter{p.s, f}, src)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return n, err
}

func bearer(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") || len(r.Header.Values("Authorization")) != 1 {
		return ""
	}
	return token
}

func (s *relay) authorize(next func(http.ResponseWriter, *http.Request, *room) error) operation {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := roomID(bearer(r))
		s.mu.Lock()
		rm := s.rooms[id]
		s.mu.Unlock()
		if rm == nil {
			return status(401)
		}
		if !time.Now().Before(rm.expires) {
			return status(410)
		}
		return next(w, r, rm)
	}
}

func (s *relay) create(w http.ResponseWriter, r *http.Request) error {
	if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.hostToken)) != 1 {
		return status(401)
	}
	p, err := s.begin()
	if err != nil {
		return err
	}
	defer p.discard()
	token := rand.Text()
	id := roomID(token)
	rm := &room{dir: filepath.Join(s.dataDir, id), expires: time.Now().UTC().Add(s.ttl), changed: make(chan struct{})}
	if _, err := p.store("expires", strings.NewReader(rm.expires.Format(time.RFC3339Nano))); err != nil {
		return err
	}
	if err := p.commit(rm.dir); err != nil {
		return err
	}
	s.mu.Lock()
	s.rooms[id] = rm
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(201)
	json.NewEncoder(w).Encode(map[string]any{"room_id": id, "token": token, "expires_at": rm.expires})
	return nil
}

func number(q url.Values, key string) (int, error) {
	if !q.Has(key) {
		return 0, nil
	}
	if len(q[key]) != 1 {
		return 0, status(400)
	}
	return strconv.Atoi(q.Get(key))
}

func (rm *room) path(id int, name string) string {
	return filepath.Join(rm.dir, strconv.Itoa(id), name)
}

func (s *relay) read(w http.ResponseWriter, r *http.Request, rm *room) error {
	q, err := url.ParseQuery(r.URL.RawQuery)
	after, aerr := number(q, "after")
	wait, werr := number(q, "wait")
	if err != nil || aerr != nil || werr != nil || after < 0 || wait < 0 || wait > 120 {
		return status(400)
	}
	s.mu.Lock()
	last, changed := rm.last, rm.changed
	s.mu.Unlock()
	if after > last {
		return status(400)
	}
	if after == last && wait > 0 {
		timer := time.NewTimer(min(time.Duration(wait)*time.Second, time.Until(rm.expires)))
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return nil
		case <-changed:
		case <-timer.C:
		}
		s.mu.Lock()
		last = rm.last
		s.mu.Unlock()
	}
	if !time.Now().Before(rm.expires) {
		return status(410)
	}
	var page bytes.Buffer
	page.WriteString(`{"messages":[`)
	next := after
	for next < last && next-after < 128 {
		data, err := os.ReadFile(rm.path(next+1, "message.json"))
		if err != nil {
			return err
		}
		if next > after {
			if page.Len()+len(data)+32 > pageBytes {
				break
			}
			page.WriteByte(',')
		}
		page.Write(data)
		next++
		if page.Len() >= pageBytes {
			break
		}
	}
	fmt.Fprintf(&page, `],"next":%d}`, next)
	w.Header().Set("Content-Type", "application/json")
	w.Write(page.Bytes())
	return nil
}

var validName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

func readField(src io.Reader, limit int64) (string, error) {
	data, err := io.ReadAll(io.LimitReader(src, limit+1))
	if int64(len(data)) > limit {
		return "", status(413)
	}
	if err != nil || !utf8.Valid(data) {
		return "", status(400)
	}
	return string(data), nil
}

func (p *pending) parse(r *http.Request, m *message) error {
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch kind {
	case "application/json":
		body, err := readField(r.Body, 6*maxText+1024)
		if err != nil {
			return err
		}
		var fields map[string]string
		if json.Unmarshal([]byte(body), &fields) != nil || len(fields) != 2 {
			return status(400)
		}
		m.From, m.Text = fields["from"], fields["text"]
	case "multipart/form-data":
		form, err := r.MultipartReader()
		if err != nil {
			return status(400)
		}
		seen := make(map[string]bool)
		for {
			part, err := form.NextRawPart()
			if err == io.EOF {
				break
			}
			if err != nil || seen[part.FormName()] {
				return status(400)
			}
			name := part.FormName()
			if name != "file" && part.FileName() != "" {
				return status(400)
			}
			seen[name] = true
			switch name {
			case "from":
				m.From, err = readField(part, 32)
				if err != nil {
					return status(400)
				}
			case "text":
				m.Text, err = readField(part, maxText)
			case "file":
				filename := part.FileName()
				if filename == "" || !utf8.ValidString(filename) || utf8.RuneCountInString(filename) > 255 {
					return status(400)
				}
				n, err := p.store("file", io.LimitReader(part, maxFile+1))
				if err != nil {
					if errors.Is(err, io.ErrUnexpectedEOF) {
						return status(400)
					}
					return err
				}
				if n > maxFile {
					return status(413)
				}
				m.File = &attachment{Name: filename, Bytes: n}
			default:
				return status(400)
			}
			if err != nil {
				return err
			}
		}
		if m.File == nil {
			return status(400)
		}
	default:
		return status(415)
	}
	if !validName.MatchString(m.From) || m.Text == "" {
		return status(400)
	}
	if len(m.Text) > maxText {
		return status(413)
	}
	return nil
}

func (s *relay) post(w http.ResponseWriter, r *http.Request, rm *room) error {
	p, err := s.begin()
	if err != nil {
		return err
	}
	defer p.discard()
	var m message
	if err := p.parse(r, &m); err != nil {
		return err
	}
	data, err := s.publish(p, rm, m)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(201)
	w.Write(data)
	return nil
}

func (s *relay) publish(p *pending, rm *room, m message) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m.ID, m.At = rm.last+1, time.Now().UTC()
	if !m.At.Before(rm.expires) {
		return nil, status(410)
	}
	data, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if _, err := p.store("message.json", bytes.NewReader(data)); err != nil {
		return nil, err
	}
	if err := p.commit(filepath.Join(rm.dir, strconv.Itoa(m.ID))); err != nil {
		return nil, err
	}
	rm.last = m.ID
	close(rm.changed)
	rm.changed = make(chan struct{})
	return data, nil
}

func (s *relay) download(w http.ResponseWriter, r *http.Request, rm *room) error {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 {
		return status(404)
	}
	f, err := os.Open(rm.path(id, "file"))
	if errors.Is(err, os.ErrNotExist) {
		return status(404)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	if r.Method != http.MethodHead {
		if n, err := io.Copy(w, f); err != nil || n != info.Size() {
			panic(http.ErrAbortHandler)
		}
	}
	return nil
}
