package skillstore

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newListTestServer(t *testing.T, skillCount int) *httptest.Server {
	t.Helper()
	s := openTestStore(t)
	sourceID := insertTestSource(t, s)
	for i := 0; i < skillCount; i++ {
		name := fmt.Sprintf("skill-%02d", i)
		if _, err := s.db.Exec(`INSERT INTO skills (source_id, name, skill_md, source_path, content_hash, created_at, updated_at)
			VALUES (?, ?, '# x', ?, 'h', 0, 0)`, sourceID, name, fmt.Sprintf("skills/%d", i)); err != nil {
			t.Fatalf("insert skill %d: %v", i, err)
		}
	}
	mux := http.NewServeMux()
	RegisterHandlers(mux, s)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func getSkillIDs(t *testing.T, url string) (int, []int64, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, string(body)
	}
	var skills []Skill
	if err := json.Unmarshal(body, &skills); err != nil {
		t.Fatalf("decode %s: %v", url, err)
	}
	ids := make([]int64, len(skills))
	for i, sk := range skills {
		ids[i] = sk.ID
	}
	return resp.StatusCode, ids, string(body)
}

// Paging until a short page reads every skill exactly once. Before offset was
// read, every page was page one and such a caller never stopped.
func TestPagingSkillsReadsEveryRowOnce(t *testing.T) {
	srv := newListTestServer(t, 7)
	seen := map[int64]bool{}
	for offset := 0; ; offset += 3 {
		status, ids, body := getSkillIDs(t, fmt.Sprintf("%s/skills?limit=3&offset=%d", srv.URL, offset))
		if status != http.StatusOK {
			t.Fatalf("offset %d: %d %s", offset, status, body)
		}
		for _, id := range ids {
			if seen[id] {
				t.Fatalf("offset %d returned skill %d again", offset, id)
			}
			seen[id] = true
		}
		if len(ids) < 3 {
			break
		}
		if offset > 30 {
			t.Fatal("paging never reached a short page")
		}
	}
	if len(seen) != 7 {
		t.Fatalf("paging read %d skills, want 7", len(seen))
	}
	_, all, _ := getSkillIDs(t, srv.URL+"/skills")
	if len(all) != 7 {
		t.Fatalf("no limit read %d skills, want every one of 7", len(all))
	}
}

func TestSkillListRefusesALimitOrOffsetItCannotHonor(t *testing.T) {
	srv := newListTestServer(t, 1)
	for _, allowed := range []string{"", "?limit=1", fmt.Sprintf("?limit=%d", maximumSkillListLimit), "?limit=5&offset=0", "?limit=5&offset=9"} {
		if status, _, body := getSkillIDs(t, srv.URL+"/skills"+allowed); status != http.StatusOK {
			t.Errorf("GET /skills%s = %d %s, want 200", allowed, status, body)
		}
	}
	refused := map[string]string{
		fmt.Sprintf("?limit=%d", maximumSkillListLimit+1): fmt.Sprintf("between 1 and %d", maximumSkillListLimit),
		"?limit=0":            "between 1 and",
		"?limit=-1":           "between 1 and",
		"?limit=abc":          "between 1 and",
		"?limit=5&offset=-1":  "0 or more",
		"?limit=5&offset=abc": "0 or more",
		"?offset=5":           "offset needs a limit",
	}
	for query, want := range refused {
		status, _, body := getSkillIDs(t, srv.URL+"/skills"+query)
		if status != http.StatusBadRequest || !strings.Contains(body, want) {
			t.Errorf("GET /skills%s = %d %s, want 400 saying %q", query, status, body, want)
		}
	}
}
