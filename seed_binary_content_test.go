package skillstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// theBytesOfAGzipHeader are not valid UTF-8 (0x8b, 0xff and 0xc3 0x28 are not
// legal sequences), so encoding/json writes them as U+FFFD when they travel as a
// JSON string. A skill's scripts/*.tar.gz looks like this, and on 2026-11-29 one
// such file accounted for 79,427 of skill-store's 79,555 seed version rows.
var theBytesOfAGzipHeader = []byte{0x1f, 0x8b, 0x08, 0x00, 0xff, 0xc3, 0x28, 0x00, 'o', 'k'}

func insertTestSkill(t *testing.T, s *Store) int64 {
	t.Helper()
	sourceID := insertTestSource(t, s)
	res, err := s.db.Exec(`INSERT INTO skills (source_id, name, skill_md, source_path, content_hash, created_at, updated_at)
		VALUES (?, 'binary-files', '# x', 'skills/binary-files', 'h', 0, 0)`, sourceID)
	if err != nil {
		t.Fatalf("insert skill: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("skill id: %v", err)
	}
	return id
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestVersionContentCarriesTheExactBytesOfABinaryFileAsBase64(t *testing.T) {
	s := openTestStore(t)
	skillID := insertTestSkill(t, s)
	v, err := s.AppendSeedVersion(skillID, "scripts/archive.tar.gz", theBytesOfAGzipHeader, SeedSourceIngest, "", "")
	if err != nil {
		t.Fatalf("append version: %v", err)
	}
	mux := http.NewServeMux()
	RegisterHandlers(mux, s)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(fmt.Sprintf("%s/versions/%d/content", srv.URL, v.ID))
	if err != nil {
		t.Fatalf("get content: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET content -> %d %s", resp.StatusCode, body)
	}
	var payload struct {
		Content       string `json:"content"`
		ContentBase64 string `json:"content_base64"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(payload.ContentBase64)
	if err != nil {
		t.Fatalf("content_base64 %q is not base64: %v", payload.ContentBase64, err)
	}
	if !bytes.Equal(decoded, theBytesOfAGzipHeader) {
		t.Errorf("content_base64 decodes to %x, want %x", decoded, theBytesOfAGzipHeader)
	}
	if sha256Hex(decoded) != v.SHA256 {
		t.Errorf("decoded bytes hash to %s, but the version row says %s", sha256Hex(decoded), v.SHA256)
	}
	// The control: the string field is the one that loses bytes. If this ever
	// passes, the test above no longer shows why content_base64 exists.
	if bytes.Equal([]byte(payload.Content), theBytesOfAGzipHeader) {
		t.Errorf("the JSON string field kept non-UTF-8 bytes intact; this test's premise is wrong")
	}
}

func TestDriftSentAsBase64IsStoredByteForByte(t *testing.T) {
	s := openTestStore(t)
	skillID := insertTestSkill(t, s)
	mux := http.NewServeMux()
	RegisterHandlers(mux, s)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	status, body := postJSON(t, srv.URL+"/seed/drift", map[string]any{
		"machine_id":     "m1",
		"skill_id":       skillID,
		"relpath":        "scripts/archive.tar.gz",
		"content":        string(theBytesOfAGzipHeader),
		"content_base64": base64.StdEncoding.EncodeToString(theBytesOfAGzipHeader),
	})
	if status != http.StatusOK {
		t.Fatalf("POST /seed/drift -> %d %s", status, body)
	}
	var v SeedFileVersion
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode version: %v", err)
	}
	if v.SHA256 != sha256Hex(theBytesOfAGzipHeader) {
		t.Errorf("drift stored with sha %s, want the sha of the bytes the runner holds, %s", v.SHA256, sha256Hex(theBytesOfAGzipHeader))
	}
	stored, err := s.ReadSeedVersionContent(v.ID)
	if err != nil {
		t.Fatalf("read stored content: %v", err)
	}
	if !bytes.Equal(stored, theBytesOfAGzipHeader) {
		t.Errorf("stored drift is %x, want %x", stored, theBytesOfAGzipHeader)
	}
}

// A runner built before content_base64 existed sends only "content". Its drift
// must still be kept, as it was before.
func TestDriftFromARunnerThatSendsOnlyTheStringIsStillKept(t *testing.T) {
	s := openTestStore(t)
	skillID := insertTestSkill(t, s)
	mux := http.NewServeMux()
	RegisterHandlers(mux, s)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	status, body := postJSON(t, srv.URL+"/seed/drift", map[string]any{
		"machine_id": "m1",
		"skill_id":   skillID,
		"relpath":    "SKILL.md",
		"content":    "# edited on the runner\n",
	})
	if status != http.StatusOK {
		t.Fatalf("POST /seed/drift -> %d %s", status, body)
	}
	var v SeedFileVersion
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode version: %v", err)
	}
	stored, err := s.ReadSeedVersionContent(v.ID)
	if err != nil {
		t.Fatalf("read stored content: %v", err)
	}
	if string(stored) != "# edited on the runner\n" {
		t.Errorf("stored drift is %q", stored)
	}
}

func TestDriftWithContentBase64ThatIsNotBase64IsA400AndStoresNothing(t *testing.T) {
	s := openTestStore(t)
	skillID := insertTestSkill(t, s)
	mux := http.NewServeMux()
	RegisterHandlers(mux, s)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	status, body := postJSON(t, srv.URL+"/seed/drift", map[string]any{
		"machine_id":     "m1",
		"skill_id":       skillID,
		"relpath":        "SKILL.md",
		"content":        "x",
		"content_base64": "not base64!",
	})
	if status != http.StatusBadRequest {
		t.Fatalf("POST /seed/drift with bad base64 -> %d %s, want 400", status, body)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM seed_file_versions`).Scan(&rows); err != nil {
		t.Fatalf("count versions: %v", err)
	}
	if rows != 0 {
		t.Errorf("a refused drift left %d version rows", rows)
	}
}
