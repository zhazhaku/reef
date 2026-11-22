package ui

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zhazhaku/reef/pkg/media"
	"github.com/zhazhaku/reef/pkg/providers/protocoltypes"
	"github.com/zhazhaku/reef/pkg/session"
)

// ImportMode controls how an imported .reefsession is applied.
type ImportMode string

const (
	// ImportOverwrite replaces the session's jsonl/meta entirely (same key).
	ImportOverwrite ImportMode = "overwrite"
	// ImportMerge appends imported messages to the existing session history.
	ImportMerge ImportMode = "merge"
	// ImportAsNew rewrites the scope and derives a brand-new session key.
	ImportAsNew ImportMode = "as_new"
)

// reefSessionFormatVersion is the .reefsession manifest schema version.
const reefSessionFormatVersion = 1

// manifestMedia describes one media file bundled inside the .reefsession.
type manifestMedia struct {
	Ref         string `json:"ref"`
	File        string `json:"file"`
	Filename    string `json:"filename,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	MimeType    string `json:"mime_type,omitempty"`
	Source      string `json:"source,omitempty"`
}

// reefSessionManifest is the top-level manifest inside a .reefsession ZIP.
type reefSessionManifest struct {
	FormatVersion int             `json:"format_version"`
	ExportedAt    string          `json:"exported_at"`
	Source        string          `json:"source,omitempty"`
	SourceKey     string          `json:"source_key"`
	Scope         json.RawMessage `json:"scope,omitempty"`
	MessageCount  int             `json:"message_count"`
	Summary       string          `json:"summary,omitempty"`
	Media         []manifestMedia `json:"media"`
	Unresolved    []string        `json:"unresolved"`
}

// mediaRefPattern matches a media:// reference embedded in message content
// (e.g. the "[image: media://<uuid>]" form produced by load_image.go).
var mediaRefPattern = regexp.MustCompile(`media://[^\s\]]+`)

// ReefSessionIO implements .reefsession packing/unpacking (A4). It is pure
// library code — no HTTP wiring — so the session API handlers can call
// ExportSession/ImportSession directly. Messages are serialized straight from
// the JSONL lines (providers.Message), never through a seahorse round-trip,
// so reasoning_content / tool_calls / media survive export.
type ReefSessionIO struct {
	// jsonlDir is the sessions directory holding {key}.jsonl and {key}.meta.json.
	jsonlDir string
	// mediaStore resolves media:// refs to local files for export, and
	// registers imported files for future resolution. May be nil; then media
	// is skipped and refs are reported unresolved.
	mediaStore media.MediaStore
}

// NewReefSessionIO creates a session export/import helper.
func NewReefSessionIO(jsonlDir string, mediaStore media.MediaStore) *ReefSessionIO {
	return &ReefSessionIO{jsonlDir: jsonlDir, mediaStore: mediaStore}
}

// sessionJSONLPath returns the jsonl path for a session key (mirrors the
// pkg/memory JSONLStore naming).
func sessionJSONLPath(dir, key string) string {
	return filepath.Join(dir, sanitizeSessionKey(key)+".jsonl")
}

// sessionMetaPath returns the meta path for a session key.
func sessionMetaPath(dir, key string) string {
	return filepath.Join(dir, sanitizeSessionKey(key)+".meta.json")
}

// sanitizeSessionKey mirrors pkg/memory.sanitizeKey so paths stay consistent.
func sanitizeSessionKey(key string) string {
	s := strings.ReplaceAll(key, ":", "_")
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	return s
}

// --- Export ---

// ExportSession packs a session into a .reefsession ZIP. The returned bytes
// contain manifest.json + meta.json + session.jsonl + media files. Missing
// media are recorded in manifest.unresolved without aborting the export.
func (io *ReefSessionIO) ExportSession(sessionKey string) ([]byte, error) {
	jsonlPath := sessionJSONLPath(io.jsonlDir, sessionKey)
	metaPath := sessionMetaPath(io.jsonlDir, sessionKey)

	jsonlData, err := os.ReadFile(jsonlPath)
	if err != nil {
		if os.IsNotExist(err) {
			// A session may exist with metadata but no messages yet; export an
			// empty history so the endpoint still returns a valid package.
			jsonlData = []byte{}
		} else {
			return nil, fmt.Errorf("export session jsonl: %w", err)
		}
	}

	metaData, err := os.ReadFile(metaPath)
	if err != nil {
		// meta is optional — a session may not have flushed metadata yet.
		metaData = nil
	}

	// Parse messages in place to collect media refs without re-serializing.
	messageCount := 0
	mediaItems := make([]manifestMedia, 0)
	unresolved := make([]string, 0)
	if io.mediaStore != nil {
		messageCount, mediaItems, unresolved = io.collectMedia(sessionKey, jsonlData)
	}

	manifest := reefSessionManifest{
		FormatVersion: reefSessionFormatVersion,
		ExportedAt:    time.Now().UTC().Format(time.RFC3339),
		SourceKey:     sessionKey,
		MessageCount:  messageCount,
		Media:         mediaItems,
		Unresolved:    unresolved,
	}
	if len(metaData) > 0 {
		var meta map[string]any
		if err := json.Unmarshal(metaData, &meta); err == nil {
			if scope, ok := meta["scope"].(json.RawMessage); ok {
				manifest.Scope = scope
			}
			if summary, ok := meta["summary"].(string); ok {
				manifest.Summary = summary
			}
		}
	}
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("export manifest: %w", err)
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	if err := addZipEntry(zw, "manifest.json", manifestData); err != nil {
		return nil, err
	}
	if err := addZipEntry(zw, "meta.json", metaData); err != nil {
		return nil, err
	}
	if err := addZipEntry(zw, "session.jsonl", jsonlData); err != nil {
		return nil, err
	}

	// Copy each resolved media file into media/{sanitized_key}/{uuid}{ext}.
	for _, m := range mediaItems {
		localPath, err := io.mediaStore.Resolve(m.Ref)
		if err != nil {
			continue // already tracked as unresolved by collectMedia
		}
		data, err := os.ReadFile(localPath)
		if err != nil {
			continue
		}
		if err := addZipEntry(zw, m.File, data); err != nil {
			return nil, err
		}
	}

	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("export zip close: %w", err)
	}
	return buf.Bytes(), nil
}

// collectMedia scans the raw jsonl for media refs (Message.Media field and
// media:// refs embedded in Content) and resolves them to manifest entries.
func (io *ReefSessionIO) collectMedia(sessionKey string, jsonlData []byte) (int, []manifestMedia, []string) {
	mediaItems := make([]manifestMedia, 0)
	unresolved := make([]string, 0)
	seen := map[string]bool{}
	count := 0

	sc := newLineScanner(jsonlData)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		count++
		var msg protocoltypes.Message
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		refs := extractMediaRefs(&msg)
		for _, ref := range refs {
			if seen[ref] {
				continue
			}
			seen[ref] = true
			localPath, mmeta, err := io.mediaStore.ResolveWithMeta(ref)
			if err != nil {
				unresolved = append(unresolved, ref)
				continue
			}
			ext := filepath.Ext(localPath)
			rel := "media/" + sanitizeSessionKey(sessionKey) + "/" + uuid.New().String() + ext
			mediaItems = append(mediaItems, manifestMedia{
				Ref:         ref,
				File:        rel,
				Filename:    mmeta.Filename,
				ContentType: mmeta.ContentType,
				MimeType:    mmeta.ContentType,
				Source:      mmeta.Source,
			})
		}
	}
	return count, mediaItems, unresolved
}

// extractMediaRefs returns all media:// refs referenced by a message.
func extractMediaRefs(msg *protocoltypes.Message) []string {
	var refs []string
	refs = append(refs, msg.Media...)
	refs = append(refs, mediaRefPattern.FindAllString(msg.Content, -1)...)
	return refs
}

// --- Import ---

// ImportSession applies a .reefsession ZIP according to mode and returns the
// effective session id, session key, and any media refs that could not be
// restored. In ImportAsNew mode a fresh key is derived so routing is never
// clobbered.
func (io *ReefSessionIO) ImportSession(zipData []byte, mode ImportMode) (string, string, []string, error) {
	zr, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil {
		return "", "", nil, fmt.Errorf("import zip open: %w", err)
	}

	files := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		files[f.Name] = f
	}

	manifestData, ok := files["manifest.json"]
	if !ok {
		return "", "", nil, fmt.Errorf("import: missing manifest.json")
	}
	var manifest reefSessionManifest
	mb, err := readZipFile(manifestData)
	if err != nil {
		return "", "", nil, fmt.Errorf("import manifest read: %w", err)
	}
	if err := json.Unmarshal(mb, &manifest); err != nil {
		return "", "", nil, fmt.Errorf("import manifest decode: %w", err)
	}
	if manifest.FormatVersion != reefSessionFormatVersion {
		return "", "", nil, fmt.Errorf("import: unsupported format_version %d", manifest.FormatVersion)
	}

	jsonlData, err := readZipFile(files["session.jsonl"])
	if err != nil {
		return "", "", nil, fmt.Errorf("import session.jsonl: %w", err)
	}
	metaData, err := readZipFile(files["meta.json"])
	if err != nil && !os.IsNotExist(err) && !strings.Contains(err.Error(), "not found") {
		return "", "", nil, fmt.Errorf("import meta.json: %w", err)
	}

	sessionKey, err := io.applySession(mode, manifest, jsonlData, metaData)
	if err != nil {
		return "", "", nil, err
	}

	// Restore media files: unpack bundled media into the media store so future
	// Resolve(ref) calls work. Failures are non-fatal and reported.
	unresolved := append([]string(nil), manifest.Unresolved...)
	if io.mediaStore != nil {
		for _, m := range manifest.Media {
			zf, ok := files[m.File]
			if !ok {
				unresolved = append(unresolved, m.Ref)
				continue
			}
			data, err := readZipFile(zf)
			if err != nil {
				unresolved = append(unresolved, m.Ref)
				continue
			}
			localPath, err := io.writeImportedMedia(m.File, data)
			if err != nil {
				unresolved = append(unresolved, m.Ref)
				continue
			}
			meta := media.MediaMeta{
				Filename: m.Filename,
				Source:   m.Source,
			}
			if _, err := io.mediaStore.Store(localPath, meta, "reefsession:"+sessionKey); err != nil {
				unresolved = append(unresolved, m.Ref)
			}
		}
	} else {
		unresolved = append(unresolved, "media-store-unavailable")
	}

	return sessionKey, sessionKey, unresolved, nil
}

// applySession writes jsonl/meta for the given mode and returns the effective
// session key.
func (io *ReefSessionIO) applySession(mode ImportMode, manifest reefSessionManifest, jsonlData, metaData []byte) (string, error) {
	key := manifest.SourceKey
	if key == "" {
		return "", fmt.Errorf("import: manifest missing source_key")
	}

	if mode == ImportAsNew {
		// Derive a fresh key: reuse the exported scope when present, otherwise
		// fall back to a "ui" channel scope with a fresh chat value. The new
		// scope is persisted (chat value rewritten) so the returned key always
		// matches the stored meta key.
		key = newSessionKeyForImport(manifest.Scope)
	}

	jsonlPath := sessionJSONLPath(io.jsonlDir, key)
	metaPath := sessionMetaPath(io.jsonlDir, key)

	switch mode {
	case ImportOverwrite, ImportAsNew:
		if err := os.MkdirAll(io.jsonlDir, 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(jsonlPath, jsonlData, 0o644); err != nil {
			return "", fmt.Errorf("import write jsonl: %w", err)
		}
		if len(metaData) > 0 {
			// Rewrite the meta key/scope to match the effective session key so
			// the file name, meta.key and detail responses all agree (P1-5).
			metaData = normalizeImportedMeta(metaData, key, manifest.Scope)
			if err := os.WriteFile(metaPath, metaData, 0o644); err != nil {
				return "", fmt.Errorf("import write meta: %w", err)
			}
		}
	case ImportMerge:
		if err := mergeJSONLFiles(jsonlPath, jsonlData); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("import: unknown mode %q", mode)
	}

	return key, nil
}

// newSessionKeyForImport produces a fresh session key for as_new imports. It
// keeps the exported channel/account but rewrites the chat dimension value so
// the old key is never reused and the new key is derived through the standard
// scope hash (BuildSessionKey), matching how live ui sessions are keyed.
func newSessionKeyForImport(scopeJSON json.RawMessage) string {
	scope, ok := decodeScopeForImport(scopeJSON)
	if !ok {
		scope = session.SessionScope{
			Version:    session.ScopeVersionV1,
			Channel:    "ui",
			Account:    "default",
			Dimensions: []string{"chat"},
			Values:     map[string]string{},
		}
	}
	if scope.Values == nil {
		scope.Values = map[string]string{}
	}
	scope.Values["chat"] = "direct:" + generateUISessionID()
	return session.BuildSessionKey(scope)
}

// decodeScopeForImport unmarshals a JSON scope into a SessionScope, returning
// false when the payload is absent or malformed.
func decodeScopeForImport(raw json.RawMessage) (session.SessionScope, bool) {
	if len(raw) == 0 {
		return session.SessionScope{}, false
	}
	var scope session.SessionScope
	if err := json.Unmarshal(raw, &scope); err != nil {
		return session.SessionScope{}, false
	}
	return scope, true
}

// normalizeImportedMeta rewrites the key/scope fields of a raw meta.json so
// they agree with the effective session key after import. When the scope from
// the export manifest is available it is used (already rewritten for as_new);
// otherwise the current meta scope is kept and only the key is updated.
func normalizeImportedMeta(metaData []byte, key string, exportScope json.RawMessage) []byte {
	var meta map[string]any
	if err := json.Unmarshal(metaData, &meta); err != nil {
		return metaData
	}
	meta["key"] = key
	if len(exportScope) > 0 {
		meta["scope"] = exportScope
	} else if _, ok := meta["scope"]; !ok {
		meta["scope"] = map[string]any{
			"version":    session.ScopeVersionV1,
			"channel":    "ui",
			"account":    "default",
			"dimensions": []string{"chat"},
			"values":     map[string]string{"chat": "direct:" + key},
		}
	}
	out, err := json.Marshal(meta)
	if err != nil {
		return metaData
	}
	return out
}

// mergeJSONLFiles appends the imported lines to an existing session file.
func mergeJSONLFiles(path string, incoming []byte) error {
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("import merge read: %w", err)
	}
	var buf bytes.Buffer
	if len(existing) > 0 && !bytes.HasSuffix(existing, []byte("\n")) {
		buf.Write(existing)
		buf.WriteByte('\n')
	} else {
		buf.Write(existing)
	}
	buf.Write(incoming)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

// writeImportedMedia writes an extracted media file to a stable import dir and
// returns its local path (which the MediaStore will register).
func (io *ReefSessionIO) writeImportedMedia(rel string, data []byte) (string, error) {
	// Keep imported media out of the main sessions dir.
	importDir := filepath.Join(filepath.Dir(io.jsonlDir), "media_import")
	if err := os.MkdirAll(importDir, 0o755); err != nil {
		return "", err
	}
	name := sanitizeSessionKey(rel)
	localPath := filepath.Join(importDir, name)
	if err := os.WriteFile(localPath, data, 0o644); err != nil {
		return "", err
	}
	return localPath, nil
}

// --- helpers ---

func addZipEntry(zw *zip.Writer, name string, data []byte) error {
	if data == nil {
		return nil
	}
	w, err := zw.Create(name)
	if err != nil {
		return fmt.Errorf("zip create %s: %w", name, err)
	}
	if _, err := w.Write(data); err != nil {
		return fmt.Errorf("zip write %s: %w", name, err)
	}
	return nil
}

func readZipFile(f *zip.File) ([]byte, error) {
	if f == nil {
		return nil, fmt.Errorf("not found")
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// newLineScanner iterates over the lines of data.
func newLineScanner(data []byte) *lineScanner {
	return &lineScanner{data: data}
}

type lineScanner struct {
	data []byte
	pos  int
}

func (s *lineScanner) Scan() bool {
	return s.pos < len(s.data)
}

func (s *lineScanner) Bytes() []byte {
	start := s.pos
	for s.pos < len(s.data) && s.data[s.pos] != '\n' {
		s.pos++
	}
	line := s.data[start:s.pos]
	if s.pos < len(s.data) {
		s.pos++ // skip '\n'
	}
	return bytes.TrimSpace(line)
}
