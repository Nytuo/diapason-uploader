// Package tagger writes tags into the files of a library whose server
// (Navidrome and other Subsonic servers) can't. It is off unless enabled and
// deliberately narrow: a token of its own, only the configured folders, only
// audio files that already exist, a backup before every change, and nothing at
// all when read-only.
package tagger

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.senan.xyz/taglib"
)

const (
	// ServiceName is how the app recognises the tagger.
	ServiceName = "diapason-tagger"
	version     = 1
	workMarker  = ".diapason-work"
)

// supported are the extensions of the formats TagLib can both read and write.
var supported = map[string]bool{
	".mp3": true, ".mp2": true, ".aac": true,
	".flac": true, ".ogg": true, ".oga": true, ".opus": true, ".spx": true,
	".m4a": true, ".m4b": true, ".m4p": true, ".mp4": true, ".alac": true,
	".wav": true, ".aif": true, ".aiff": true, ".aifc": true,
	".wma": true, ".asf": true, ".ape": true, ".wv": true, ".mpc": true,
	".tta": true, ".dsf": true, ".dff": true,
}

// Config is what the tagger is allowed to do.
type Config struct {
	Libraries   []string
	BackupDir   string
	ReadOnly    bool
	KeepBackups time.Duration
}

// Error is a refusal meant for the person using the app.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func refuse(status int, code, message string) error { return &Error{status, code, message} }

type known struct {
	Ref  string `json:"ref"`
	Size int64  `json:"size"`
}

// Tagger serves one set of libraries.
type Tagger struct {
	cfg    Config
	roots  []string
	backup string

	analysis sync.Mutex

	// One file operation at a time: no two requests rewrite the same file together.
	mu sync.Mutex
	// Song id of the Subsonic server -> file, so a file stays found after its
	// tags (and size) changed.
	known     map[string]known
	bySize    map[string][]string
	indexedAt time.Time
}

func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}

func realPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// Open checks the folders, refusing to start on anything unsafe.
func Open(cfg Config) (*Tagger, error) {
	if len(cfg.Libraries) == 0 {
		return nil, errors.New("no library folder")
	}
	t := &Tagger{cfg: cfg, known: map[string]known{}}
	for _, library := range cfg.Libraries {
		root, err := realPath(library)
		if err != nil {
			return nil, fmt.Errorf("library folder %s: %w", library, err)
		}
		t.roots = append(t.roots, root)
	}
	if err := os.MkdirAll(cfg.BackupDir, 0o755); err != nil {
		return nil, fmt.Errorf("backup folder: %w", err)
	}
	backup, err := realPath(cfg.BackupDir)
	if err != nil {
		return nil, fmt.Errorf("backup folder: %w", err)
	}
	for _, root := range t.roots {
		if within(backup, root) {
			return nil, fmt.Errorf("the backup folder %s must be outside the library %s", backup, root)
		}
	}
	t.backup = backup
	t.loadKnown()
	t.prune()
	return t, nil
}

// ReadOnly reports whether the tagger refuses every change.
func (t *Tagger) ReadOnly() bool { return t.cfg.ReadOnly }

// Health describes the service.
func (t *Tagger) Health() map[string]any {
	return map[string]any{"service": ServiceName, "version": version, "readOnly": t.cfg.ReadOnly, "libraries": len(t.roots)}
}

// ---------------------------------------------------------------- locating

func extension(path string) string { return strings.ToLower(filepath.Ext(path)) }

// resolve returns the file behind ref ("library index:relative path"), refusing
// anything that leads outside that library.
func (t *Tagger) resolve(ref string) (string, error) {
	head, relative, found := strings.Cut(ref, ":")
	index, err := strconv.Atoi(head)
	if !found || err != nil || index < 0 || index >= len(t.roots) {
		return "", refuse(http.StatusBadRequest, "bad_reference", "Unknown file reference")
	}
	if slices.Contains(strings.FieldsFunc(relative, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
		return "", refuse(http.StatusForbidden, "outside_library", "Path leaves the library")
	}
	real, err := filepath.EvalSymlinks(t.roots[index] + string(filepath.Separator) + relative)
	if err != nil {
		return "", refuse(http.StatusNotFound, "file_gone", "The file is gone")
	}
	if !within(real, t.roots[index]) {
		return "", refuse(http.StatusForbidden, "outside_library", "Path leaves the library")
	}
	if info, err := os.Stat(real); err != nil || !info.Mode().IsRegular() {
		return "", refuse(http.StatusNotFound, "file_gone", "The file is gone")
	}
	if !supported[extension(real)] {
		return "", refuse(http.StatusUnsupportedMediaType, "unsupported_type", "Not a supported audio file")
	}
	return real, nil
}

func (t *Tagger) refOf(real string) (string, bool) {
	for i, root := range t.roots {
		if real != root && within(real, root) {
			return fmt.Sprintf("%d:%s", i, strings.TrimPrefix(strings.TrimPrefix(real, root), string(filepath.Separator))), true
		}
	}
	return "", false
}

func titled(path, title string) bool {
	if title == "" {
		return false
	}
	properties, err := taglib.ReadTags(path)
	if err != nil {
		return false
	}
	found := fieldsOf("", properties)["title"]
	return len(found) > 0 && strings.EqualFold(found[0], strings.TrimSpace(title))
}

func sizeOf(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return info.Size()
}

func (t *Tagger) index() map[string][]string {
	index := map[string][]string{}
	for _, root := range t.roots {
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() || !supported[extension(path)] || strings.Contains(path, workMarker) {
				return nil
			}
			if info, err := d.Info(); err == nil {
				key := fmt.Sprintf("%s/%d", extension(path), info.Size())
				index[key] = append(index[key], path)
			}
			return nil
		})
	}
	t.indexedAt, t.bySize = time.Now(), index
	return index
}

// Song is what a Subsonic server says about a track.
type Song struct {
	ID     string `json:"id"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Suffix string `json:"suffix"`
	Title  string `json:"title"`
}

// locate finds the file of a Subsonic song. The path such servers report is
// often made up from the tags, so a file only counts when its size or title
// agrees; failing that, the library is searched for the song's exact size.
func (t *Tagger) locate(song Song) (string, error) {
	ext := ""
	if song.Suffix != "" {
		ext = "." + strings.ToLower(song.Suffix)
	}
	agrees := func(path string) bool {
		return (ext == "" || extension(path) == ext) && ((song.Size > 0 && sizeOf(path) == song.Size) || titled(path, song.Title))
	}

	if k, ok := t.known[song.ID]; ok && song.ID != "" {
		if path, err := t.resolve(k.Ref); err != nil {
			delete(t.known, song.ID)
		} else if sizeOf(path) == k.Size || titled(path, song.Title) {
			return k.Ref, nil
		}
	}

	if song.Path != "" {
		for i, root := range t.roots {
			relative := strings.TrimPrefix(song.Path, root+string(filepath.Separator))
			if filepath.IsAbs(relative) {
				continue
			}
			if path, err := t.resolve(fmt.Sprintf("%d:%s", i, relative)); err == nil && agrees(path) {
				if ref, ok := t.refOf(path); ok {
					return ref, nil
				}
			}
		}
	}

	noMatch := refuse(http.StatusNotFound, "no_match", "No file matches this song")
	if song.Size <= 0 || ext == "" {
		return "", noMatch
	}
	index := t.bySize
	if index == nil {
		index = t.index()
	}
	key := fmt.Sprintf("%s/%d", ext, song.Size)
	matches := index[key]
	if len(matches) == 0 && time.Since(t.indexedAt) > 30*time.Second {
		matches = t.index()[key]
	}
	var byTitle []string
	for _, m := range matches {
		if titled(m, song.Title) {
			byTitle = append(byTitle, m)
		}
	}
	pick := ""
	switch {
	case len(byTitle) == 1:
		pick = byTitle[0]
	case len(byTitle) > 1 || len(matches) > 1:
		return "", refuse(http.StatusConflict, "ambiguous", "Several files match this song; refusing to guess")
	case len(matches) == 1 && song.Title == "":
		// A lone file of exactly this size, with no title to compare.
		pick = matches[0]
	}
	if ref, ok := t.refOf(pick); ok {
		return ref, nil
	}
	return "", noMatch
}

// ---------------------------------------------------------------- operations

func versionOf(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d-%d", info.Size(), info.ModTime().UnixMilli()), nil
}

type openFile struct {
	tags       map[string][]string
	properties taglib.Properties
}

func readFile(path string) (openFile, error) {
	tags, err := taglib.ReadTags(path)
	if err == nil {
		var properties taglib.Properties
		if properties, err = taglib.ReadProperties(path); err == nil {
			return openFile{tags, properties}, nil
		}
	}
	return openFile{}, &Error{http.StatusUnsupportedMediaType, "unsupported_type", "Unsupported or damaged audio file"}
}

func (t *Tagger) describe(ref string) (map[string]any, error) {
	path, err := t.resolve(ref)
	if err != nil {
		return nil, err
	}
	file, err := readFile(path)
	if err != nil {
		return nil, err
	}
	v, err := versionOf(path)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ref": ref, "version": v, "readOnly": t.cfg.ReadOnly, "tags": fieldsOf(file.properties.Format, file.tags)}
	data, mime, err := coverOf(path, file.properties)
	if err != nil {
		return nil, err
	}
	if data != nil {
		out["cover"] = map[string]string{"mime": mime, "data": base64.StdEncoding.EncodeToString(data)}
	}
	return out, nil
}

// ReadRequest names a file either by an earlier ref or by describing the song.
type ReadRequest struct {
	Ref  string `json:"ref"`
	Song *Song  `json:"song"`
}

// Read returns the tags of a file.
func (t *Tagger) Read(_ context.Context, r ReadRequest) (map[string]any, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ref := r.Ref
	if ref == "" {
		if r.Song == nil {
			return nil, refuse(http.StatusBadRequest, "bad_request", "A song or a ref is needed")
		}
		var err error
		if ref, err = t.locate(*r.Song); err != nil {
			return nil, err
		}
	}
	out, err := t.describe(ref)
	if err == nil && r.Song != nil && r.Song.ID != "" {
		t.remember(r.Song.ID, ref)
	}
	return out, err
}

// CoverChange removes or replaces the front cover.
type CoverChange struct {
	Action string `json:"action"`
	Data   []byte `json:"data"`
}

// WriteRequest sets Fields to the values in Tags, if the file is still at Version.
type WriteRequest struct {
	Ref     string              `json:"ref"`
	Version string              `json:"version"`
	Fields  []string            `json:"fields"`
	Tags    map[string][]string `json:"tags"`
	Cover   *CoverChange        `json:"cover"`
}

func (t *Tagger) writable() error {
	if t.cfg.ReadOnly {
		return refuse(http.StatusForbidden, "read_only", "The tagger is read-only")
	}
	return nil
}

// Write changes tags in a copy of the file, reads it back, then swaps it in.
func (t *Tagger) Write(_ context.Context, r WriteRequest) (map[string]any, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.writable(); err != nil {
		return nil, err
	}
	path, err := t.resolve(r.Ref)
	if err != nil {
		return nil, err
	}
	if v, err := versionOf(path); err != nil {
		return nil, err
	} else if v != r.Version {
		return nil, refuse(http.StatusConflict, "changed", "The file changed since it was read; reload it")
	}
	for _, f := range r.Fields {
		if !knownField(f) {
			return nil, refuse(http.StatusBadRequest, "bad_request", "Unknown field "+f)
		}
	}
	if c := r.Cover; c != nil && c.Action != "remove" && (c.Action != "replace" || len(c.Data) == 0) {
		return nil, refuse(http.StatusBadRequest, "bad_request", "Unknown cover action")
	}
	if len(r.Fields) == 0 && r.Cover == nil {
		return t.describe(r.Ref)
	}

	backup, err := t.backUp(r.Ref, path)
	if err != nil {
		return nil, fmt.Errorf("back up: %w", err)
	}
	err = swapIn(path, path, func(work string) error {
		file, err := readFile(work)
		if err != nil {
			return err
		}
		if len(r.Fields) > 0 {
			if file.properties.Format == "mp4" {
				if err := upperReplayGain(work); err != nil {
					return fmt.Errorf("prepare MP4 tags: %w", err)
				}
			}
			if err := taglib.WriteTags(work, changesFor(file.properties.Format, file.tags, r.Fields, r.Tags), 0); err != nil {
				return fmt.Errorf("write tags: %w", err)
			}
		}
		if r.Cover != nil {
			var data []byte
			if r.Cover.Action == "replace" {
				data = r.Cover.Data
			}
			if err := setCover(work, data); err != nil {
				return err
			}
		}
		written, err := readFile(work)
		if err != nil {
			return err
		}
		lost := lostFields(r.Fields, r.Tags, fieldsOf(written.properties.Format, written.tags))
		if r.Cover != nil && (r.Cover.Action == "replace") != (len(written.properties.Images) > 0) {
			lost = append(lost, "cover")
		}
		if len(lost) > 0 {
			return refuse(http.StatusInternalServerError, "not_kept",
				"This format didn't keep: "+strings.Join(lost, ", ")+". Nothing was changed.")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	t.bySize = nil
	for id, k := range t.known {
		if k.Ref == r.Ref {
			t.remember(id, r.Ref)
		}
	}
	t.audit(map[string]any{"action": "write", "ref": r.Ref, "backup": backup, "fields": r.Fields})
	t.prune()
	out, err := t.describe(r.Ref)
	if err == nil {
		out["backup"] = backup
	}
	return out, err
}

func copyTo(source, target string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	return errors.Join(err, out.Close())
}

// swapIn copies source next to target, lets change edit the copy, and renames it
// over target, which keeps its permissions.
func swapIn(source, target string, change func(work string) error) error {
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	work := target + workMarker + extension(target)
	_ = os.Remove(work)
	if err := copyTo(source, work); err != nil {
		_ = os.Remove(work)
		return fmt.Errorf("copy: %w", err)
	}
	defer os.Remove(work)
	if change != nil {
		if err := change(work); err != nil {
			return err
		}
	}
	if err := os.Chmod(work, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Rename(work, target)
}

func (t *Tagger) backUp(ref, path string) (string, error) {
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	id := fmt.Sprintf("%d-%s", time.Now().UnixMilli(), hex.EncodeToString(random))
	dir := filepath.Join(t.backup, "files", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := copyTo(path, filepath.Join(dir, "original")); err != nil {
		return "", err
	}
	return id, os.WriteFile(filepath.Join(dir, "ref"), []byte(ref), 0o644)
}

var backupID = regexp.MustCompile(`^\d+-[0-9a-f]+$`)

// RestoreRequest names a backup returned by an earlier write.
type RestoreRequest struct {
	Backup string `json:"backup"`
}

// Restore puts an original back.
func (t *Tagger) Restore(_ context.Context, r RestoreRequest) (map[string]any, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.writable(); err != nil {
		return nil, err
	}
	if !backupID.MatchString(r.Backup) {
		return nil, refuse(http.StatusBadRequest, "bad_request", "Unknown backup")
	}
	dir := filepath.Join(t.backup, "files", r.Backup)
	ref, err := os.ReadFile(filepath.Join(dir, "ref"))
	if err != nil {
		return nil, refuse(http.StatusNotFound, "backup_gone", "That backup is gone")
	}
	path, err := t.resolve(string(ref))
	if err != nil {
		return nil, err
	}
	if err := swapIn(filepath.Join(dir, "original"), path, nil); err != nil {
		return nil, fmt.Errorf("restore: %w", err)
	}
	t.bySize = nil
	t.audit(map[string]any{"action": "restore", "ref": string(ref), "backup": r.Backup})
	return t.describe(string(ref))
}

// ---------------------------------------------------------------- state

func (t *Tagger) audit(entry map[string]any) {
	entry["at"] = time.Now().UTC().Format(time.RFC3339Nano)
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	log.Printf("tagger %s", line)
	f, err := os.OpenFile(filepath.Join(t.backup, "audit.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err == nil {
		_, err = f.Write(append(line, '\n'))
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		log.Printf("tagger: audit log: %v", err)
	}
}

func (t *Tagger) prune() {
	dir := filepath.Join(t.backup, "files")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	oldest := time.Now().Add(-t.cfg.KeepBackups).UnixMilli()
	for _, e := range entries {
		head, _, _ := strings.Cut(e.Name(), "-")
		if made, err := strconv.ParseInt(head, 10, 64); err == nil && e.IsDir() && made < oldest {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

func (t *Tagger) loadKnown() {
	data, err := os.ReadFile(filepath.Join(t.backup, "songs.json"))
	if err != nil {
		return
	}
	if err := json.Unmarshal(data, &t.known); err != nil || t.known == nil {
		log.Printf("tagger: ignoring an unreadable song index: %v", err)
		t.known = map[string]known{}
	}
}

func (t *Tagger) remember(id, ref string) {
	path, err := t.resolve(ref)
	if err != nil {
		return
	}
	k := known{ref, sizeOf(path)}
	if t.known[id] == k {
		return
	}
	t.known[id] = k
	data, err := json.Marshal(t.known)
	if err == nil {
		err = os.WriteFile(filepath.Join(t.backup, "songs.json"), data, 0o644)
	}
	if err != nil {
		log.Printf("tagger: song index: %v", err)
	}
}
