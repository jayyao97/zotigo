package zotigod

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"
)

// Serialize conflict checks and writes across all clients of this daemon.
var workspaceFileWrites sync.Mutex

type fileRequest struct {
	StreamVideo     bool    `json:"streamVideo"`
	IncludeVideo    bool    `json:"includeVideo"`
	ExplicitOpen    bool    `json:"explicitOpen"`
	ImageOnly       bool    `json:"imageOnly"`
	Path            string  `json:"path"`
	SessionID       string  `json:"sessionId"`
	BasePath        string  `json:"basePath"`
	BaseKind        string  `json:"baseKind"`
	Content         string  `json:"content"`
	ExpectedMtimeMs float64 `json:"expectedMtimeMs"`
}
type textFileSnapshot struct {
	Path      string  `json:"path"`
	Name      string  `json:"name"`
	Content   string  `json:"content"`
	SizeBytes int64   `json:"sizeBytes"`
	MtimeMs   float64 `json:"mtimeMs"`
	ReadOnly  bool    `json:"readOnly"`
}
type imageFileSnapshot struct {
	Path       string  `json:"path"`
	Name       string  `json:"name"`
	MediaType  string  `json:"mediaType"`
	DataBase64 string  `json:"dataBase64"`
	SizeBytes  int64   `json:"sizeBytes"`
	MtimeMs    float64 `json:"mtimeMs"`
}

const maximumImagePreviewBytes = 10 * 1024 * 1024

func (h *handler) handleWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/files/capabilities" && r.Method == http.MethodGet {
		writeAPIJSON(w, http.StatusOK, map[string]bool{"read": true, "write": true, "list": true, "image": true, "explicit_open": true, "video_stream": true})
		return
	}
	var input fileRequest
	streaming := r.URL.Path == "/files/video"
	if streaming && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		q := r.URL.Query()
		input.Path, input.SessionID, input.ExplicitOpen = q.Get("path"), q.Get("sessionId"), q.Get("explicitOpen") == "true"
	} else if streaming || r.Method != http.MethodPost {
		writeAPIError(w, 405, "method not allowed")
		return
	} else if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 7*1024*1024)).Decode(&input); err != nil {
		writeAPIError(w, 400, "invalid file request")
		return
	}
	requested := input.Path
	if strings.HasPrefix(requested, "file:") {
		u, e := url.Parse(requested)
		if e != nil || u.Host != "" && u.Host != "localhost" {
			writeAPIError(w, 400, "invalid file URL")
			return
		}
		requested = u.Path
	}
	if !filepath.IsAbs(requested) {
		base := input.BasePath
		if input.BaseKind == "file" {
			base = filepath.Dir(base)
		}
		if !filepath.IsAbs(base) {
			writeAPIError(w, 400, "relative file link has no working directory")
			return
		}
		requested = filepath.Join(base, requested)
	}
	// Range requests recheck the same read scope on every seek. Explicit
	// video reads and files in the session directory need no project scan.
	var roots []string
	var err error
	if streaming && input.ExplicitOpen {
		roots = []string{filepath.VolumeName(requested) + string(filepath.Separator)}
	} else {
		roots = h.sessionFileRoots(r, input.SessionID)
		if streaming && len(roots) > 0 {
			if root, relative, resolved, e := openWorkspaceFileRoot(requested, roots); e == nil {
				defer func() { _ = root.Close() }()
				serveWorkspaceVideo(w, r, root, relative, resolved, true)
				return
			}
		}
		roots, err = h.appendCatalogRoots(r, roots)
	}
	if err != nil {
		writeAPIError(w, 500, "could not load workspace roots")
		return
	}
	root, relative, resolved, err := openWorkspaceFileRoot(requested, roots)
	outsideRoots := err != nil
	// Explicit user reads may leave registered roots; writes never inherit this permission.
	if outsideRoots && input.ExplicitOpen && r.URL.Path == "/files/open" {
		root, relative, resolved, err = openWorkspaceFileRoot(requested, []string{filepath.VolumeName(requested) + string(filepath.Separator)})
	}
	if err != nil {
		if input.ImageOnly && !input.ExplicitOpen && r.URL.Path == "/files/open" {
			writeAPIJSON(w, 200, map[string]string{"kind": "requires_confirmation"})
			return
		}
		writeAPIError(w, 403, "path does not exist or is outside registered workspaces")
		return
	}
	defer func() { _ = root.Close() }()
	if streaming {
		serveWorkspaceVideo(w, r, root, relative, resolved, streaming)
		return
	}
	if r.URL.Path == "/files/save" {
		workspaceFileWrites.Lock()
		defer workspaceFileWrites.Unlock()
		snapshot, e := readWorkspaceText(root, relative, resolved)
		if e != nil || snapshot == nil || snapshot.ReadOnly {
			writeAPIError(w, 400, "only small UTF-8 text files can be saved")
			return
		}
		if snapshot.MtimeMs != input.ExpectedMtimeMs {
			writeAPIError(w, 409, "file changed on disk; reopen before saving")
			return
		}
		if len(input.Content) > 1024*1024 || strings.ContainsRune(input.Content, 0) {
			writeAPIError(w, 400, "file content is not editable text")
			return
		}
		file, e := root.OpenFile(relative, os.O_WRONLY, 0)
		if e != nil {
			writeAPIError(w, 400, "cannot open file for writing")
			return
		}
		_, e = file.WriteAt([]byte(input.Content), 0)
		if e == nil {
			e = file.Truncate(int64(len(input.Content)))
		}
		closeErr := file.Close()
		if e != nil || closeErr != nil {
			writeAPIError(w, 500, "file save failed")
			return
		}
		snapshot, e = readWorkspaceText(root, relative, resolved)
		if e != nil {
			writeAPIError(w, 500, "saved file could not be read")
			return
		}
		writeAPIJSON(w, 200, snapshot)
		return
	}
	if info, statErr := root.Stat(relative); statErr == nil && info.IsDir() {
		if input.ImageOnly {
			writeAPIError(w, 400, "path is a directory, not an image")
			return
		}
		writeAPIJSON(w, 200, map[string]any{"kind": "directory", "path": resolved})
		return
	}
	image, err := readWorkspaceImage(root, relative, resolved)
	if err != nil {
		writeAPIError(w, 400, "file cannot be read")
		return
	}
	if image != nil {
		writeAPIJSON(w, 200, map[string]any{"kind": "image", "file": image})
		return
	}
	if input.ImageOnly {
		writeAPIError(w, 400, "file is not a supported image or exceeds the preview limit")
		return
	}
	if input.IncludeVideo {
		if input.StreamVideo && videoType(resolved) != "" {
			serveWorkspaceVideo(w, r, root, relative, resolved, false)
			return
		}
		video, videoErr := readWorkspaceVideo(root, relative, resolved)
		if videoErr != nil {
			writeAPIError(w, 400, videoErr.Error())
			return
		}
		if video != nil {
			writeAPIJSON(w, 200, map[string]any{"kind": "video", "file": video})
			return
		}
	}
	snapshot, err := readWorkspaceText(root, relative, resolved)
	if err != nil {
		writeAPIError(w, 400, "file cannot be read")
		return
	}
	if snapshot == nil {
		writeAPIJSON(w, 200, map[string]any{"kind": "system", "path": resolved})
		return
	}
	if outsideRoots {
		snapshot.ReadOnly = true
	}
	writeAPIJSON(w, 200, map[string]any{"kind": "text", "file": snapshot})
}

func readWorkspaceImage(root *os.Root, relative, resolved string) (*imageFileSnapshot, error) {
	extension := strings.ToLower(filepath.Ext(resolved))
	if !supportedImageExtension(extension) {
		return nil, nil
	}
	info, err := root.Stat(relative)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maximumImagePreviewBytes {
		return nil, nil
	}
	file, err := root.Open(relative)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maximumImagePreviewBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maximumImagePreviewBytes {
		return nil, nil
	}
	mediaType := imageMediaType(extension, data)
	if mediaType == "" {
		return nil, nil
	}
	return &imageFileSnapshot{
		Path: resolved, Name: filepath.Base(resolved), MediaType: mediaType,
		DataBase64: base64.StdEncoding.EncodeToString(data), SizeBytes: int64(len(data)),
		MtimeMs: float64(info.ModTime().UnixNano()) / 1e6,
	}, nil
}

func supportedImageExtension(extension string) bool {
	switch extension {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".bmp", ".ico", ".svg":
		return true
	default:
		return false
	}
}

func imageMediaType(extension string, data []byte) string {
	switch strings.ToLower(extension) {
	case ".png":
		if bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
			return "image/png"
		}
	case ".jpg", ".jpeg":
		if len(data) >= 3 && bytes.Equal(data[:3], []byte{0xff, 0xd8, 0xff}) {
			return "image/jpeg"
		}
	case ".gif":
		if bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")) {
			return "image/gif"
		}
	case ".webp":
		if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
			return "image/webp"
		}
	case ".avif":
		if len(data) >= 12 && string(data[4:8]) == "ftyp" && (string(data[8:12]) == "avif" || string(data[8:12]) == "avis") {
			return "image/avif"
		}
	case ".bmp":
		if bytes.HasPrefix(data, []byte("BM")) {
			return "image/bmp"
		}
	case ".ico":
		if bytes.HasPrefix(data, []byte{0, 0, 1, 0}) {
			return "image/x-icon"
		}
	case ".svg":
		decoder := xml.NewDecoder(bytes.NewReader(data))
		for {
			token, err := decoder.Token()
			if err != nil {
				return ""
			}
			if start, ok := token.(xml.StartElement); ok {
				if strings.EqualFold(start.Name.Local, "svg") {
					return "image/svg+xml"
				}
				return ""
			}
		}
	}
	return ""
}

func openWorkspaceFileRoot(requested string, roots []string) (*os.Root, string, string, error) {
	resolved, err := filepath.EvalSymlinks(requested)
	if err != nil {
		return nil, "", "", err
	}
	for _, candidate := range roots {
		parent, e := filepath.EvalSymlinks(candidate)
		if e != nil {
			continue
		}
		rel, e := filepath.Rel(parent, resolved)
		if e != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			continue
		}
		root, e := os.OpenRoot(parent)
		if e == nil {
			return root, rel, resolved, nil
		}
	}
	return nil, "", "", errors.New("outside workspace")
}

func readWorkspaceText(root *os.Root, relative, resolved string) (*textFileSnapshot, error) {
	info, err := root.Stat(relative)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	file, err := root.Open(relative)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err = file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 5*1024*1024 {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(file, 5*1024*1024+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 5*1024*1024 || bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return nil, nil
	}
	return &textFileSnapshot{Path: resolved, Name: filepath.Base(resolved), Content: string(data), SizeBytes: int64(len(data)), MtimeMs: float64(info.ModTime().UnixNano()) / 1e6, ReadOnly: len(data) > 1024*1024}, nil
}

func (h *handler) workspaceFileRoots(r *http.Request, sessionID string) ([]string, error) {
	return h.appendCatalogRoots(r, h.sessionFileRoots(r, sessionID))
}

func (h *handler) sessionFileRoots(r *http.Request, sessionID string) []string {
	var roots []string
	if sessionID != "" {
		if session, ok := h.registry.Get(sessionID); ok && session.WorkingDirectory != "" {
			roots = append(roots, session.WorkingDirectory)
		} else if h.store != nil {
			if session, err := h.store.Get(r.Context(), sessionID); err == nil && session != nil {
				roots = append(roots, session.WorkingDirectory)
			}
		}
	}
	return roots
}

func (h *handler) appendCatalogRoots(r *http.Request, roots []string) ([]string, error) {
	if h.catalog == nil {
		return roots, nil
	}
	projects, err := h.catalog.ListProjects(r.Context())
	if err != nil {
		return nil, err
	}
	for _, project := range projects {
		sources, err := h.catalog.ListSources(r.Context(), project.ID)
		if err != nil {
			return nil, fmt.Errorf("sources: %w", err)
		}
		for _, source := range sources {
			roots = append(roots, source.CanonicalPath)
		}
		workspaces, err := h.catalog.ListWorkspaces(r.Context(), project.ID, false)
		if err != nil {
			return nil, fmt.Errorf("workspaces: %w", err)
		}
		for _, workspace := range workspaces {
			roots = append(roots, workspace.RootPath)
		}
	}
	return roots, nil
}

const maxVideoBytes = 512 << 20

func videoType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	default:
		return ""
	}
}

func videoHeader(mediaType string, data []byte) bool {
	if mediaType == "video/webm" {
		return bytes.HasPrefix(data, []byte{0x1a, 0x45, 0xdf, 0xa3})
	}
	return mediaType != "" && len(data) >= 12 && string(data[4:8]) == "ftyp"
}

// Open and authorize each seek independently. The player pins the revision
// from the metadata response with If-Match rather than mixing two files.
func serveWorkspaceVideo(w http.ResponseWriter, r *http.Request, root *os.Root, relative, resolved string, streaming bool) {
	mediaType := videoType(resolved)
	info, err := root.Stat(relative)
	if mediaType == "" || err != nil || !info.Mode().IsRegular() {
		writeAPIError(w, 400, "not a video file")
		return
	}
	f, err := root.Open(relative)
	if err != nil {
		writeAPIError(w, 400, "video cannot be read")
		return
	}
	defer func() { _ = f.Close() }()
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeAPIError(w, 400, "video is not a regular file")
		return
	}
	if info.Size() > maxVideoBytes {
		writeAPIError(w, 413, "video exceeds 512 MiB")
		return
	}
	var header [12]byte
	n, _ := f.ReadAt(header[:], 0)
	if !videoHeader(mediaType, header[:n]) {
		writeAPIError(w, 400, "file is not a supported video")
		return
	}
	tag := fmt.Sprintf(`"%x-%x"`, info.ModTime().UnixNano(), info.Size())
	if !streaming {
		writeAPIJSON(w, 200, map[string]any{"kind": "videoStream", "file": map[string]any{
			"path": resolved, "mediaType": mediaType, "sizeBytes": info.Size(), "etag": tag,
		}})
		return
	}
	w.Header().Set("ETag", tag)
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, filepath.Base(resolved), info.ModTime(), io.NewSectionReader(f, 0, info.Size()))
}

// Existing clients request an inline snapshot, which must stay bounded.
func readWorkspaceVideo(root *os.Root, relative, resolved string) (*imageFileSnapshot, error) {
	mediaType := videoType(resolved)
	if mediaType == "" {
		return nil, nil
	}
	const limit = 32 * 1024 * 1024
	file, err := root.Open(relative)
	if err != nil {
		return nil, errors.New("video cannot be read")
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("video is not a regular file")
	}
	if info.Size() > limit {
		return nil, errors.New("video preview is limited to 32 MB")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, errors.New("video cannot be read")
	}
	if len(data) > limit {
		return nil, errors.New("video preview is limited to 32 MB")
	}
	if !videoHeader(mediaType, data) {
		return nil, errors.New("file is not a supported video")
	}
	return &imageFileSnapshot{Path: resolved, Name: filepath.Base(resolved), MediaType: mediaType,
		DataBase64: base64.StdEncoding.EncodeToString(data), SizeBytes: int64(len(data)), MtimeMs: float64(info.ModTime().UnixMilli())}, nil
}
