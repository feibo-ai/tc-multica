package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// cliConfigFixture builds a CLIConfig for skillsSyncCheck tests; an empty
// serverURL yields an incomplete config (the skipped path).
func cliConfigFixture(serverURL string) cli.CLIConfig {
	if serverURL == "" {
		return cli.CLIConfig{}
	}
	return cli.CLIConfig{ServerURL: serverURL, Token: "test-token", WorkspaceID: "ws-1"}
}

func TestBuildSkillMd(t_ *testing.T) {
	skill := map[string]any{
		"name":             "tc-render",
		"description":      `He said "hi" and used a \ backslash`,
		"owner_user_id":    "11111111-1111-1111-1111-111111111111",
		"last_reviewed_at": "2026-06-09",
		"content":          "\n# tc-render\n\nbody line\n",
	}
	md := buildSkillMd(skill)

	// frontmatter present + description YAML-escaped (\" and \\)
	for _, want := range []string{
		"---\n",
		"name: tc-render\n",
		`description: "He said \"hi\" and used a \\ backslash"`,
	} {
		if !strings.Contains(md, want) {
			t_.Errorf("buildSkillMd missing %q\n---\n%s", want, md)
		}
	}
	// SPEC-CLEAN: governance columns must NOT leak into frontmatter even when
	// present on the record (agentskills.io allows name+description only;
	// pulled files must survive a spec-strict lint round-trip).
	for _, banned := range []string{"owner:", "last_reviewed_at:"} {
		if strings.Contains(md, banned) {
			t_.Errorf("buildSkillMd leaked governance field %q\n---\n%s", banned, md)
		}
	}
	// body preserved exactly, after the closing frontmatter fence + blank line
	if !strings.HasSuffix(md, "\n# tc-render\n\nbody line\n") {
		t_.Errorf("body not preserved at tail:\n%s", md)
	}
	// exactly two frontmatter fences
	if n := strings.Count(md, "---\n"); n != 2 {
		t_.Errorf("expected 2 frontmatter fences, got %d", n)
	}
}

func TestEstimateSkillTokens(t_ *testing.T) {
	cases := map[string]int{
		"":                    0,
		"one two three":       3,  // 3 words * 1.3 = 3.9 -> 3
		"a b c d e f g h i j": 13, // 10 * 1.3 = 13
	}
	for body, want := range cases {
		if got := estimateSkillTokens(body); got != want {
			t_.Errorf("estimateSkillTokens(%q) = %d, want %d", body, got, want)
		}
	}
}

func TestEstimateSkillTokensCJKAware(t_ *testing.T) {
	// 10 CJK runes with no whitespace: the old whitespace-split estimate saw
	// ONE word (-> 1 token); CJK-aware counts each rune.
	cjk := strings.Repeat("汉", 10)
	if got := estimateSkillTokens(cjk); got != 10 {
		t_.Errorf("pure CJK: got %d, want 10", got)
	}
	// Mixed: 4 CJK runes + 2 ASCII words -> 4 + floor(2*1.3) = 6
	if got := estimateSkillTokens("计划批准 go now"); got != 6 {
		t_.Errorf("mixed: got %d, want 6", got)
	}
}

func skillRecordFixture(name string) map[string]any {
	return map[string]any{
		"name":        name,
		"description": "d",
		"content":     "\n# body\n",
		"files": []any{
			map[string]any{"path": "references/a.md", "content": "A\n"},
			map[string]any{"path": "../escape.md", "content": "evil"},
		},
	}
}

func TestWriteSkillDirAtomicSwapReplacesWholeDir(t *testing.T) {
	dir := t.TempDir()
	skill := skillRecordFixture("tc-x")

	n, err := writeSkillDirAtomic(dir, "tc-x", skill, false)
	if err != nil {
		t.Fatalf("first write: %v", err)
	}
	if n != 1 {
		t.Fatalf("files written = %d, want 1 (traversal path must be skipped)", n)
	}
	// plant a stray file: the swap must drop it (pull is authoritative)
	stray := dir + "/tc-x/stale-extra.md"
	if err := os.WriteFile(stray, []byte("old"), 0o644); err != nil {
		t.Fatalf("plant stray: %v", err)
	}
	if _, err := writeSkillDirAtomic(dir, "tc-x", skill, false); err != nil {
		t.Fatalf("second write: %v", err)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatalf("stray file survived the swap: %v", err)
	}
	got, err := os.ReadFile(dir + "/tc-x/SKILL.md")
	if err != nil || !strings.Contains(string(got), "name: tc-x") {
		t.Fatalf("SKILL.md after swap: %q err=%v", got, err)
	}
	if _, err := os.Stat(dir + "/tc-x.pull-backup"); !os.IsNotExist(err) {
		t.Fatalf("backup dir left behind: %v", err)
	}
}

func TestWriteSkillDirAtomicRefusesSymlinkWithoutForce(t *testing.T) {
	dir := t.TempDir()
	real := t.TempDir()
	if err := os.Symlink(real, dir+"/tc-x"); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	skill := skillRecordFixture("tc-x")
	if _, err := writeSkillDirAtomic(dir, "tc-x", skill, false); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink refusal, got %v", err)
	}
	// the git-side dir must be untouched
	if _, err := os.Stat(real + "/SKILL.md"); !os.IsNotExist(err) {
		t.Fatalf("refusal must not write through the symlink: %v", err)
	}
	// --force replaces the link with a physical copy
	if _, err := writeSkillDirAtomic(dir, "tc-x", skill, true); err != nil {
		t.Fatalf("force write: %v", err)
	}
	if fi, err := os.Lstat(dir + "/tc-x"); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected physical dir after --force, got %v err=%v", fi, err)
	}
}

func TestSkillsSyncCheck(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	skill := skillRecordFixture("tc-x")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/skills":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "s1", "name": "tc-x"}})
		case "/api/skills/s1":
			_ = json.NewEncoder(w).Encode(skill)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := cliConfigFixture(srv.URL)
	// nothing pulled yet -> WARN with missing count
	c := skillsSyncCheck(cfg)
	if c.OK || !strings.Contains(c.Detail, "missing") {
		t.Fatalf("expected missing-drift WARN, got %+v", c)
	}
	// pull, then in-sync
	dir := home + "/.claude/skills"
	if _, err := writeSkillDirAtomic(dir, "tc-x", skill, false); err != nil {
		t.Fatalf("write: %v", err)
	}
	c = skillsSyncCheck(cfg)
	if !c.OK || !strings.Contains(c.Detail, "in sync") {
		t.Fatalf("expected in-sync OK, got %+v", c)
	}
	// incomplete config -> skipped, never a failure
	c = skillsSyncCheck(cliConfigFixture(""))
	if !c.OK || !strings.Contains(c.Detail, "skipped") {
		t.Fatalf("expected skipped OK, got %+v", c)
	}
}

func TestSkillDirStatus(t *testing.T) {
	dir := t.TempDir()
	skill := skillRecordFixture("tc-x")
	if got := skillDirStatus(dir, "tc-x", skill); got != "missing" {
		t.Fatalf("status before pull = %q, want missing", got)
	}
	if _, err := writeSkillDirAtomic(dir, "tc-x", skill, false); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := skillDirStatus(dir, "tc-x", skill); got != "in-sync" {
		t.Fatalf("status after pull = %q, want in-sync", got)
	}
	if err := os.WriteFile(dir+"/tc-x/references/a.md", []byte("drifted"), 0o644); err != nil {
		t.Fatalf("mutate: %v", err)
	}
	if got := skillDirStatus(dir, "tc-x", skill); got != "stale" {
		t.Fatalf("status after mutation = %q, want stale", got)
	}
}

func TestParseSkillFrontmatter(t_ *testing.T) {
	md := "---\nname: tc-x\ndescription: \"Use when: do a thing\"\nlast_reviewed_at: 2026-06-09\n---\n\n# Heading\nbody\n"
	fm, body := parseSkillFrontmatter(md)
	if fm["name"] != "tc-x" {
		t_.Errorf("name = %q", fm["name"])
	}
	// value keeps text after the first colon (internal colons preserved), quotes trimmed
	if fm["description"] != "Use when: do a thing" {
		t_.Errorf("description = %q", fm["description"])
	}
	if fm["last_reviewed_at"] != "2026-06-09" {
		t_.Errorf("last_reviewed_at = %q", fm["last_reviewed_at"])
	}
	if !strings.HasPrefix(body, "\n# Heading") {
		t_.Errorf("body = %q", body)
	}
	// no frontmatter -> empty map, full text as body
	if fm2, b2 := parseSkillFrontmatter("# plain\nno fm\n"); len(fm2) != 0 || b2 != "# plain\nno fm\n" {
		t_.Errorf("no-frontmatter case: fm=%v body=%q", fm2, b2)
	}
}

func TestBuildSkillMd_NoOptionalFields(t_ *testing.T) {
	skill := map[string]any{
		"name":        "x",
		"description": "d",
		"content":     "no leading newline body",
	}
	md := buildSkillMd(skill)
	// last_reviewed_at omitted when absent
	if strings.Contains(md, "last_reviewed_at") {
		t_.Errorf("should omit last_reviewed_at when absent:\n%s", md)
	}
	// owner omitted when absent
	if strings.Contains(md, "owner:") {
		t_.Errorf("should omit owner when absent:\n%s", md)
	}
	// a blank line is inserted between frontmatter and a body lacking a leading newline
	if !strings.Contains(md, "---\n\nno leading newline body\n") {
		t_.Errorf("expected blank line before body:\n%s", md)
	}
}

func newSkillImportTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "import"}
	cmd.Flags().String("server-url", "", "")
	cmd.Flags().String("workspace-id", "", "")
	cmd.Flags().String("profile", "", "")
	cmd.Flags().String("url", "", "")
	cmd.Flags().String("on-conflict", "fail", "")
	cmd.Flags().String("output", "json", "")
	return cmd
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe stdout: %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()

	runErr := fn()
	if err := w.Close(); err != nil {
		t.Fatalf("close stdout writer: %v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	return string(out), runErr
}

func TestRunSkillImportJsonTreatsDuplicateAsConflictResult(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MULTICA_TOKEN", "test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", "workspace-123")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/api/skills/import" {
			t.Fatalf("path = %q, want /api/skills/import", r.URL.Path)
		}
		if r.Header.Get("X-Workspace-ID") != "workspace-123" {
			t.Fatalf("X-Workspace-ID = %q, want workspace-123", r.Header.Get("X-Workspace-ID"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if body["url"] != "https://skills.sh/acme/review-helper" {
			t.Fatalf("url = %v", body["url"])
		}
		if body["on_conflict"] != "fail" {
			t.Fatalf("on_conflict = %v, want fail", body["on_conflict"])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "conflict",
			"reason": "a skill with this name already exists; use --on-conflict overwrite to replace it or --on-conflict rename to import a copy",
			"existing_skill": map[string]any{
				"id":   "skill-123",
				"name": "review-helper",
			},
		})
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)

	cmd := newSkillImportTestCmd()
	_ = cmd.Flags().Set("url", "https://skills.sh/acme/review-helper")
	_ = cmd.Flags().Set("output", "json")

	out, err := captureStdout(t, func() error {
		return runSkillImport(cmd, nil)
	})
	if err == nil {
		t.Fatal("expected duplicate import to return an error")
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode stdout JSON %q: %v", out, err)
	}
	if got["status"] != "conflict" {
		t.Fatalf("status = %v", got["status"])
	}
	if !strings.Contains(strVal(got, "reason"), "--on-conflict overwrite") {
		t.Fatalf("reason = %v", got["reason"])
	}
	existing, ok := got["existing_skill"].(map[string]any)
	if !ok {
		t.Fatalf("existing_skill missing or wrong type: %#v", got["existing_skill"])
	}
	if existing["id"] != "skill-123" || existing["name"] != "review-helper" {
		t.Fatalf("existing_skill = %#v", existing)
	}
}

func TestRunSkillImportSendsOnConflictAndPrintsStructuredResult(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MULTICA_TOKEN", "test-token")
	t.Setenv("MULTICA_WORKSPACE_ID", "workspace-123")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		if body["on_conflict"] != "overwrite" {
			t.Fatalf("on_conflict = %v, want overwrite", body["on_conflict"])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "updated",
			"skill": map[string]any{
				"id":   "skill-123",
				"name": "review-helper",
			},
		})
	}))
	defer srv.Close()
	t.Setenv("MULTICA_SERVER_URL", srv.URL)

	cmd := newSkillImportTestCmd()
	_ = cmd.Flags().Set("url", "https://skills.sh/acme/review-helper")
	_ = cmd.Flags().Set("on-conflict", "overwrite")
	_ = cmd.Flags().Set("output", "json")

	out, err := captureStdout(t, func() error {
		return runSkillImport(cmd, nil)
	})
	if err != nil {
		t.Fatalf("runSkillImport returned error: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode stdout JSON %q: %v", out, err)
	}
	if got["status"] != "updated" {
		t.Fatalf("status = %v", got["status"])
	}
}

func TestRunSkillSearchRequestsSearchEndpoint(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.String()
		if r.URL.Path != "/api/skills/search" {
			t.Fatalf("expected /api/skills/search, got %s", r.URL.Path)
		}
		if r.URL.Query().Get("q") != "react hooks" {
			t.Fatalf("expected q=react hooks, got %q", r.URL.Query().Get("q"))
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"name":          "React",
				"url":           "https://clawhub.ai/ivangdavila/react",
				"source":        "clawhub.ai",
				"repo":          nil,
				"install_count": 62,
				"github_stars":  nil,
				"description":   "React engineering skill",
			},
		})
	}))
	defer srv.Close()

	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "test-token")

	cmd := &cobra.Command{Use: "search"}
	cmd.Flags().String("output", "json", "")
	cmd.Flags().String("profile", "", "")
	if err := runSkillSearch(cmd, []string{"react hooks"}); err != nil {
		t.Fatalf("runSkillSearch: %v", err)
	}
	if gotPath == "" {
		t.Fatal("expected search endpoint to be requested")
	}
}

func newSkillCreateTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "create"}
	cmd.Flags().String("server-url", "", "")
	cmd.Flags().String("workspace-id", "", "")
	cmd.Flags().String("profile", "", "")
	cmd.Flags().String("name", "", "")
	cmd.Flags().String("description", "", "")
	cmd.Flags().String("content", "", "")
	cmd.Flags().Bool("content-stdin", false, "")
	cmd.Flags().String("content-file", "", "")
	cmd.Flags().String("config", "", "")
	cmd.Flags().String("output", "json", "")
	return cmd
}

func newSkillUpdateTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "update"}
	cmd.Flags().String("server-url", "", "")
	cmd.Flags().String("workspace-id", "", "")
	cmd.Flags().String("profile", "", "")
	cmd.Flags().String("name", "", "")
	cmd.Flags().String("description", "", "")
	cmd.Flags().String("content", "", "")
	cmd.Flags().Bool("content-stdin", false, "")
	cmd.Flags().String("content-file", "", "")
	cmd.Flags().String("config", "", "")
	cmd.Flags().String("output", "json", "")
	return cmd
}

func newSkillFilesUpsertTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "upsert"}
	cmd.Flags().String("server-url", "", "")
	cmd.Flags().String("workspace-id", "", "")
	cmd.Flags().String("profile", "", "")
	cmd.Flags().String("path", "", "")
	cmd.Flags().String("content", "", "")
	cmd.Flags().Bool("content-stdin", false, "")
	cmd.Flags().String("content-file", "", "")
	cmd.Flags().String("output", "json", "")
	return cmd
}

func newSkillBodyCaptureServer(t *testing.T, wantMethod, wantPath string, body *map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != wantMethod {
			t.Fatalf("method = %s, want %s", r.Method, wantMethod)
		}
		if r.URL.Path != wantPath {
			t.Fatalf("path = %q, want %q", r.URL.Path, wantPath)
		}
		if err := json.NewDecoder(r.Body).Decode(body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "skill-123",
			"name":        "skill-name",
			"path":        "docs/SKILL.md",
			"description": "desc",
			"content":     (*body)["content"],
		})
	}))
}

func setSkillServerEnv(t *testing.T, serverURL string) {
	t.Helper()
	t.Setenv("MULTICA_SERVER_URL", serverURL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "test-token")
}

func TestRunSkillCreateReadsContentFileVerbatim(t *testing.T) {
	var body map[string]any
	srv := newSkillBodyCaptureServer(t, http.MethodPost, "/api/skills", &body)
	defer srv.Close()
	setSkillServerEnv(t, srv.URL)

	content := "标题 / Заголовок\n\nBody with `code`, \"quotes\", and a literal \\n.\n"
	path := t.TempDir() + string(os.PathSeparator) + "SKILL.md"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write skill file: %v", err)
	}

	cmd := newSkillCreateTestCmd()
	_ = cmd.Flags().Set("name", "skill-name")
	_ = cmd.Flags().Set("content-file", path)
	if _, err := captureStdout(t, func() error { return runSkillCreate(cmd, nil) }); err != nil {
		t.Fatalf("runSkillCreate: %v", err)
	}
	if body["content"] != content {
		t.Fatalf("content = %q, want verbatim %q", body["content"], content)
	}
}

func TestRunSkillCreateKeepsInlineContentLiteral(t *testing.T) {
	var body map[string]any
	srv := newSkillBodyCaptureServer(t, http.MethodPost, "/api/skills", &body)
	defer srv.Close()
	setSkillServerEnv(t, srv.URL)

	content := `regex \d and path C:\\new and literal \n done`
	cmd := newSkillCreateTestCmd()
	_ = cmd.Flags().Set("name", "skill-name")
	_ = cmd.Flags().Set("content", content)
	if _, err := captureStdout(t, func() error { return runSkillCreate(cmd, nil) }); err != nil {
		t.Fatalf("runSkillCreate: %v", err)
	}
	if body["content"] != content {
		t.Fatalf("content = %q, want literal inline %q", body["content"], content)
	}
}

func TestRunSkillUpdateReadsContentStdinVerbatim(t *testing.T) {
	var body map[string]any
	srv := newSkillBodyCaptureServer(t, http.MethodPut, "/api/skills/skill-123", &body)
	defer srv.Close()
	setSkillServerEnv(t, srv.URL)

	content := "first line\nsecond line with literal \\n\n"
	cmd := newSkillUpdateTestCmd()
	_ = cmd.Flags().Set("content-stdin", "true")
	pipeStdin(t, content, func() {
		if _, err := captureStdout(t, func() error { return runSkillUpdate(cmd, []string{"skill-123"}) }); err != nil {
			t.Fatalf("runSkillUpdate: %v", err)
		}
	})
	if body["content"] != content {
		t.Fatalf("content = %q, want verbatim %q", body["content"], content)
	}
}

func TestRunSkillFilesUpsertReadsContentFileVerbatim(t *testing.T) {
	var body map[string]any
	srv := newSkillBodyCaptureServer(t, http.MethodPut, "/api/skills/skill-123/files", &body)
	defer srv.Close()
	setSkillServerEnv(t, srv.URL)

	content := "file asset body\n\n"
	path := t.TempDir() + string(os.PathSeparator) + "asset.txt"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write content file: %v", err)
	}

	cmd := newSkillFilesUpsertTestCmd()
	_ = cmd.Flags().Set("path", "docs/SKILL.md")
	_ = cmd.Flags().Set("content-file", path)
	if _, err := captureStdout(t, func() error { return runSkillFilesUpsert(cmd, []string{"skill-123"}) }); err != nil {
		t.Fatalf("runSkillFilesUpsert: %v", err)
	}
	if body["path"] != "docs/SKILL.md" {
		t.Fatalf("path = %v", body["path"])
	}
	if body["content"] != content {
		t.Fatalf("content = %q, want verbatim %q", body["content"], content)
	}
}

func TestRunSkillContentInputsAreMutuallyExclusive(t *testing.T) {
	setSkillServerEnv(t, "http://127.0.0.1:1")

	path := t.TempDir() + string(os.PathSeparator) + "SKILL.md"
	if err := os.WriteFile(path, []byte("body"), 0o644); err != nil {
		t.Fatalf("write tempfile: %v", err)
	}

	cases := []struct {
		name string
		set  func(*cobra.Command)
	}{
		{name: "inline + stdin", set: func(cmd *cobra.Command) {
			_ = cmd.Flags().Set("content", "inline")
			_ = cmd.Flags().Set("content-stdin", "true")
		}},
		{name: "inline + file", set: func(cmd *cobra.Command) {
			_ = cmd.Flags().Set("content", "inline")
			_ = cmd.Flags().Set("content-file", path)
		}},
		{name: "stdin + file", set: func(cmd *cobra.Command) {
			_ = cmd.Flags().Set("content-stdin", "true")
			_ = cmd.Flags().Set("content-file", path)
		}},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newSkillCreateTestCmd()
			_ = cmd.Flags().Set("name", "skill-name")
			tt.set(cmd)
			err := runSkillCreate(cmd, nil)
			if err == nil {
				t.Fatalf("expected mutually-exclusive error")
			}
			if !strings.Contains(err.Error(), "mutually exclusive") {
				t.Fatalf("error = %v, want mutually exclusive", err)
			}
		})
	}
}

func TestRunSkillContentFileAndStdinRejectEmptyInput(t *testing.T) {
	setSkillServerEnv(t, "http://127.0.0.1:1")

	emptyPath := t.TempDir() + string(os.PathSeparator) + "empty.md"
	if err := os.WriteFile(emptyPath, []byte(""), 0o644); err != nil {
		t.Fatalf("write tempfile: %v", err)
	}

	cmd := newSkillCreateTestCmd()
	_ = cmd.Flags().Set("name", "skill-name")
	_ = cmd.Flags().Set("content-file", emptyPath)
	if err := runSkillCreate(cmd, nil); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("empty content-file error = %v", err)
	}

	cmd = newSkillCreateTestCmd()
	_ = cmd.Flags().Set("name", "skill-name")
	_ = cmd.Flags().Set("content-stdin", "true")
	pipeStdin(t, "", func() {
		if err := runSkillCreate(cmd, nil); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("empty content-stdin error = %v", err)
		}
	})
}

func TestRunSkillInlineEmptyContentKeepsExistingBehavior(t *testing.T) {
	var createBody map[string]any
	createSrv := newSkillBodyCaptureServer(t, http.MethodPost, "/api/skills", &createBody)
	defer createSrv.Close()
	setSkillServerEnv(t, createSrv.URL)

	createCmd := newSkillCreateTestCmd()
	_ = createCmd.Flags().Set("name", "skill-name")
	_ = createCmd.Flags().Set("content", "")
	if _, err := captureStdout(t, func() error { return runSkillCreate(createCmd, nil) }); err != nil {
		t.Fatalf("runSkillCreate: %v", err)
	}
	if _, ok := createBody["content"]; ok {
		t.Fatalf("create body unexpectedly included empty content: %#v", createBody)
	}

	var updateBody map[string]any
	updateSrv := newSkillBodyCaptureServer(t, http.MethodPut, "/api/skills/skill-123", &updateBody)
	defer updateSrv.Close()
	setSkillServerEnv(t, updateSrv.URL)

	updateCmd := newSkillUpdateTestCmd()
	_ = updateCmd.Flags().Set("content", "")
	if _, err := captureStdout(t, func() error { return runSkillUpdate(updateCmd, []string{"skill-123"}) }); err != nil {
		t.Fatalf("runSkillUpdate: %v", err)
	}
	if updateBody["content"] != "" {
		t.Fatalf("update content = %q, want empty string", updateBody["content"])
	}

	upsertCmd := newSkillFilesUpsertTestCmd()
	_ = upsertCmd.Flags().Set("path", "docs/SKILL.md")
	_ = upsertCmd.Flags().Set("content", "")
	if err := runSkillFilesUpsert(upsertCmd, []string{"skill-123"}); err == nil || !strings.Contains(err.Error(), "--content is required") {
		t.Fatalf("upsert inline empty error = %v", err)
	}
}
