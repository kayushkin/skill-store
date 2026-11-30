package skillstore

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// RegisterHandlers wires the HTTP API onto mux.
func RegisterHandlers(mux *http.ServeMux, s *Store) {
	h := &handler{s: s}

	mux.HandleFunc("GET /health", h.health)

	mux.HandleFunc("GET /sources", h.listSources)
	mux.HandleFunc("POST /sources", h.createSource)
	mux.HandleFunc("GET /sources/{id}", h.getSource)
	mux.HandleFunc("DELETE /sources/{id}", h.deleteSource)
	mux.HandleFunc("POST /sources/{id}/sync", h.syncSource)

	mux.HandleFunc("GET /skills", h.listSkills)
	mux.HandleFunc("GET /skills/{id}", h.getSkill)
	mux.HandleFunc("DELETE /skills/{id}", h.deleteSkill)
	mux.HandleFunc("GET /skills/{id}/files", h.listSkillFiles)
	mux.HandleFunc("GET /skills/{id}/files/{path...}", h.getSkillFile)
	mux.HandleFunc("POST /skills/{id}/install", h.installSkill)
	mux.HandleFunc("POST /skills/{id}/uninstall", h.uninstallSkill)

	mux.HandleFunc("GET /installations", h.listInstallations)

	// Per-machine seeding for remote runners.
	mux.HandleFunc("GET /seed/profile", h.getSeedProfile)
	mux.HandleFunc("PUT /seed/profile", h.putSeedProfile)
	mux.HandleFunc("GET /seed/manifest", h.getSeedManifest)
	mux.HandleFunc("GET /versions/{vid}/content", h.getVersionContent)
	mux.HandleFunc("POST /seed/observe", h.postSeedObserve)
	mux.HandleFunc("POST /seed/drift", h.postSeedDrift)
}

type handler struct {
	s *Store
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (h *handler) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

// ---- sources ----

func (h *handler) listSources(w http.ResponseWriter, _ *http.Request) {
	srcs, err := h.s.ListSources()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if srcs == nil {
		srcs = []Source{}
	}
	writeJSON(w, 200, srcs)
}

func (h *handler) createSource(w http.ResponseWriter, r *http.Request) {
	var src Source
	if err := json.NewDecoder(r.Body).Decode(&src); err != nil {
		writeErr(w, 400, "invalid json: "+err.Error())
		return
	}
	if src.Name == "" {
		writeErr(w, 400, "name required")
		return
	}
	if src.Kind == "" {
		src.Kind = SourceKindGit
	}
	switch src.Kind {
	case SourceKindGit:
		if src.RepoURL == "" {
			writeErr(w, 400, "repo_url required for a git source")
			return
		}
	case SourceKindLocal:
		if src.LocalPath == "" {
			writeErr(w, 400, "local_path required for a local source")
			return
		}
	default:
		writeErr(w, 400, fmt.Sprintf("unknown kind %q (want %q or %q)", src.Kind, SourceKindGit, SourceKindLocal))
		return
	}
	src.Enabled = true
	if err := h.s.UpsertSource(&src); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 201, src)
}

func (h *handler) getSource(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	src, err := h.s.GetSource(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeErr(w, 404, "source not found")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, src)
}

func (h *handler) deleteSource(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := h.s.DeleteSource(id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

func (h *handler) syncSource(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	res, err := h.s.Sync(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeErr(w, 404, "source not found")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, res)
}

// ---- skills ----

// maximumSkillListLimit is the largest page GET /skills answers. A larger limit
// is a 400 naming this number, never a shorter page, so a caller that pages until
// a short page cannot stop early. A request with no limit still reads every skill:
// bundle-store and deploy.sh read the whole list that way.
const maximumSkillListLimit = 1000

func (h *handler) listSkills(w http.ResponseWriter, r *http.Request) {
	f := ListSkillsFilter{
		SourceName:    r.URL.Query().Get("source"),
		Query:         r.URL.Query().Get("q"),
		Tag:           r.URL.Query().Get("tag"),
		InstalledOnly: r.URL.Query().Get("installed") == "true",
	}
	if sid := r.URL.Query().Get("source_id"); sid != "" {
		id, err := strconv.ParseInt(sid, 10, 64)
		if err != nil {
			writeErr(w, 400, "invalid source_id")
			return
		}
		f.SourceID = id
	}
	if lim := r.URL.Query().Get("limit"); lim != "" {
		n, err := strconv.Atoi(lim)
		if err != nil || n < 1 || n > maximumSkillListLimit {
			writeErr(w, 400, fmt.Sprintf("limit must be a whole number between 1 and %d; leave it out to read every skill", maximumSkillListLimit))
			return
		}
		f.Limit = n
	}
	if off := r.URL.Query().Get("offset"); off != "" {
		n, err := strconv.Atoi(off)
		if err != nil || n < 0 {
			writeErr(w, 400, "offset must be a whole number, 0 or more")
			return
		}
		if f.Limit == 0 {
			writeErr(w, 400, "offset needs a limit")
			return
		}
		f.Offset = n
	}
	skills, err := h.s.ListSkills(f)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if skills == nil {
		skills = []Skill{}
	}
	writeJSON(w, 200, skills)
}

func (h *handler) getSkill(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	sk, err := h.s.GetSkill(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeErr(w, 404, "skill not found")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, sk)
}

func (h *handler) deleteSkill(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := h.s.DeleteSkill(id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	_ = os.RemoveAll(h.s.SkillDir(id))
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

type skillFileEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

func (h *handler) listSkillFiles(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	dir := h.s.SkillDir(id)
	var files []skillFileEntry
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return filepath.SkipAll
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		rel, _ := filepath.Rel(dir, path)
		files = append(files, skillFileEntry{Path: rel, Size: info.Size()})
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		writeErr(w, 500, err.Error())
		return
	}
	if files == nil {
		files = []skillFileEntry{}
	}
	writeJSON(w, 200, files)
}

func (h *handler) getSkillFile(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	rel := r.PathValue("path")
	if rel == "" || strings.Contains(rel, "..") {
		writeErr(w, 400, "invalid path")
		return
	}
	base := h.s.SkillDir(id)
	full := filepath.Join(base, rel)
	// Defense in depth: reject escapes
	if !strings.HasPrefix(filepath.Clean(full), filepath.Clean(base)+string(os.PathSeparator)) {
		writeErr(w, 400, "invalid path")
		return
	}
	info, err := os.Stat(full)
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, 404, "file not found")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	if info.IsDir() {
		writeErr(w, 400, "path is a directory")
		return
	}
	ctype := mime.TypeByExtension(filepath.Ext(full))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	http.ServeFile(w, r, full)
}

func (h *handler) installSkill(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	force := r.URL.Query().Get("force") == "true"
	inst, err := h.s.Install(id, force)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeErr(w, 404, "skill not found")
			return
		}
		if errors.Is(err, ErrInstallConflict) {
			writeErr(w, 409, err.Error())
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, inst)
}

func (h *handler) uninstallSkill(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	inst, err := h.s.Uninstall(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if inst == nil {
		writeJSON(w, 200, map[string]string{"status": "not-installed"})
		return
	}
	writeJSON(w, 200, inst)
}

func (h *handler) listInstallations(w http.ResponseWriter, _ *http.Request) {
	insts, err := h.s.ListInstallations()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if insts == nil {
		insts = []Installation{}
	}
	writeJSON(w, 200, insts)
}

func parseID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid id")
	}
	return id, nil
}

// === seed endpoints ===

func (h *handler) getSeedProfile(w http.ResponseWriter, r *http.Request) {
	machineID := r.URL.Query().Get("machine_id")
	if machineID == "" {
		writeErr(w, 400, "machine_id required")
		return
	}
	prof, err := h.s.EnsureSeedProfile(machineID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, prof)
}

func (h *handler) putSeedProfile(w http.ResponseWriter, r *http.Request) {
	machineID := r.URL.Query().Get("machine_id")
	if machineID == "" {
		writeErr(w, 400, "machine_id required")
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "invalid json")
		return
	}
	prof, err := h.s.SetSeedProfileEnabled(machineID, body.Enabled)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, prof)
}

func (h *handler) getSeedManifest(w http.ResponseWriter, r *http.Request) {
	machineID := r.URL.Query().Get("machine_id")
	if machineID == "" {
		writeErr(w, 400, "machine_id required")
		return
	}
	mf, err := h.s.BuildSeedManifest(machineID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, mf)
}

func (h *handler) getVersionContent(w http.ResponseWriter, r *http.Request) {
	vid, err := strconv.ParseInt(r.PathValue("vid"), 10, 64)
	if err != nil {
		writeErr(w, 400, "bad version id")
		return
	}
	v, err := h.s.GetSeedVersion(vid)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	data, err := h.s.ReadSeedVersionContent(vid)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"version":        v,
		"content":        string(data),
		"content_base64": base64.StdEncoding.EncodeToString(data),
	})
}

// seedFileContent is a seed file's bytes as a runner sends them on drift.
//
// A JSON string holds only valid UTF-8: encoding/json writes each byte that is
// not as U+FFFD, so a binary file sent as "content" arrives damaged. Every
// version-content answer therefore carries "content_base64" as well, and a
// runner that knows it sends "content_base64" too. "content" stays for runners
// built before 2026-11-30, which do not update until the bridge serves a newer
// build.
type seedFileContent struct {
	Content       string  `json:"content"`
	ContentBase64 *string `json:"content_base64,omitempty"`
}

// bytes returns the exact bytes: decoded from content_base64 when the runner
// sent it, and from the lossy content string only when it did not.
func (c seedFileContent) bytes() ([]byte, error) {
	if c.ContentBase64 == nil {
		return []byte(c.Content), nil
	}
	decoded, err := base64.StdEncoding.DecodeString(*c.ContentBase64)
	if err != nil {
		return nil, fmt.Errorf("content_base64 is not standard base64: %w", err)
	}
	return decoded, nil
}

func (h *handler) postSeedObserve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MachineID string `json:"machine_id"`
		SkillID   int64  `json:"skill_id"`
		Relpath   string `json:"relpath"`
		SHA256    string `json:"sha256"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "invalid json")
		return
	}
	if body.MachineID == "" || body.SkillID == 0 || body.Relpath == "" {
		writeErr(w, 400, "machine_id, skill_id, relpath required")
		return
	}
	if err := h.s.RecordObservedHash(body.MachineID, body.SkillID, body.Relpath, body.SHA256); err != nil {
		if errors.Is(err, ErrReferencedRowNotFound) {
			writeErr(w, 404, "skill not found")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (h *handler) postSeedDrift(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MachineID string `json:"machine_id"`
		SkillID   int64  `json:"skill_id"`
		Relpath   string `json:"relpath"`
		seedFileContent
		Note string `json:"note,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "invalid json")
		return
	}
	if body.MachineID == "" || body.SkillID == 0 || body.Relpath == "" {
		writeErr(w, 400, "machine_id, skill_id, relpath required")
		return
	}
	content, err := body.bytes()
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	v, err := h.s.AppendSeedVersion(body.SkillID, body.Relpath, content, SeedSourceRunnerDrift, body.MachineID, body.Note)
	if err != nil {
		if errors.Is(err, ErrReferencedRowNotFound) {
			writeErr(w, 404, "skill not found")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	if err := h.s.RecordObservedHash(body.MachineID, body.SkillID, body.Relpath, v.SHA256); err != nil {
		if errors.Is(err, ErrReferencedRowNotFound) {
			writeErr(w, 404, "skill not found")
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, v)
}
