package server_test

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
	"github.com/max-zit/backupzit/internal/api"
	"github.com/max-zit/backupzit/internal/archiver"
	"github.com/max-zit/backupzit/internal/backend"
	"github.com/max-zit/backupzit/internal/fsutil"
	"github.com/max-zit/backupzit/internal/repo"
	"github.com/max-zit/backupzit/internal/server"
	"github.com/max-zit/backupzit/internal/testutil"
)

// TestFileBrowse: a file backup on network storage is browsed in the
// console; one file downloads as is, a folder as a ZIP, and ticked entries
// are restored on an agent.
func TestFileBrowse(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	s3, err := testutil.StartS3Server("backups")
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	targetID, err := e.store.CreateTarget(ctx, server.Target{Name: "s3", Kind: "s3", URL: "s3://" + s3.Host + "/backups/files?tls=false", S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	if _, err := agent.Enroll(ctx, e.ts.URL, token, e.fp, "test"); err != nil {
		t.Fatal(err)
	}
	agents, _ := e.store.ListAgents(ctx)
	a := agents[0]

	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "docs", "deep"), 0o755)
	os.WriteFile(filepath.Join(src, "docs", "report.txt"), []byte("quarterly report"), 0o644)
	os.WriteFile(filepath.Join(src, "docs", "deep", "note.md"), []byte("a note"), 0o644)
	os.WriteFile(filepath.Join(src, "top.bin"), bytes.Repeat([]byte{7}, 3000), 0o644)
	// A relative link to a file (Windows may refuse to create links).
	hasLink := os.Symlink("report.txt", filepath.Join(src, "docs", "link-report")) == nil

	jobID, err := e.store.CreateJob(ctx, server.Job{AgentID: a.ID, TargetID: targetID, Name: "Docs", Paths: []string{src}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := e.store.QueueBackup(ctx, jobID, "manual")
	run, err := e.store.ClaimRun(ctx, a.ID)
	if err != nil || run == nil || run.ID != runID {
		t.Fatalf("claim: %+v %v", run, err)
	}
	be, err := backend.Open(ctx, run.RepoURL, backend.Options{S3AccessKey: "AK", S3SecretKey: "SK"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Init(ctx, be, repo.Password(""))
	if err != nil {
		t.Fatal(err)
	}
	sn, err := archiver.Run(ctx, r, archiver.Options{Paths: []string{src}})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if err := e.store.FinishRun(ctx, a.ID, runID, api.RunResult{Status: api.StatusSuccess, SnapshotID: sn.ID.String()}); err != nil {
		t.Fatal(err)
	}

	comps, _ := fsutil.ParseSnapshotPath(src)
	docs := strings.Join(append(append([]string{}, comps...), "docs"), "/")
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	apiRestore := apiToken(t, admin, "restore")
	apiBase := fmt.Sprintf("/api/v1/runs/%d", runID)
	if code, b := apiJSONCall(t, e, apiRestore, "GET", apiBase+"/files?path="+url.QueryEscape(docs), ""); code != 200 || !strings.Contains(b, `"name":"report.txt"`) || !strings.Contains(b, `"type":"file"`) {
		t.Fatalf("API files: %d %s", code, b)
	}
	if code, b := apiJSONCall(t, e, apiRestore, "GET", apiBase+"/download?path="+url.QueryEscape(docs+"/report.txt"), ""); code != 200 || b != "quarterly report" {
		t.Fatalf("API download: %d %s", code, b)
	}
	if code, b := apiJSONCall(t, e, apiRestore, "GET", apiBase+"/download?path="+url.QueryEscape(docs), ""); code != 200 {
		t.Fatalf("API ZIP: %d %s", code, b)
	} else if _, err := zip.NewReader(strings.NewReader(b), int64(len(b))); err != nil {
		t.Fatal(err)
	}
	// Unirea fork: several paths of one folder come in one ZIP, each under its own name.
	top := strings.Join(append(append([]string{}, comps...), "top.bin"), "/")
	if code, b := apiJSONCall(t, e, apiRestore, "GET", apiBase+"/download?path="+url.QueryEscape(docs+"/deep")+"&path="+url.QueryEscape(docs+"/report.txt"), ""); code != 200 {
		t.Fatalf("API ZIP of two paths: %d %s", code, b)
	} else {
		zr, err := zip.NewReader(strings.NewReader(b), int64(len(b)))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, f := range zr.File {
			names = append(names, f.Name)
		}
		if strings.Join(names, ",") != "deep/note.md,report.txt" {
			t.Fatalf("ZIP of two paths: %v", names)
		}
	}
	// The whole backup with something else, or a path twice: once each.
	if code, b := apiJSONCall(t, e, apiRestore, "GET", apiBase+"/download?path=%2F&path="+url.QueryEscape(top), ""); code != 200 {
		t.Fatalf("root and a file: %d %s", code, b)
	} else {
		zr, err := zip.NewReader(strings.NewReader(b), int64(len(b)))
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]int{}
		for _, f := range zr.File {
			seen[f.Name]++
			if seen[f.Name] > 1 {
				t.Fatalf("%s twice in the ZIP", f.Name)
			}
		}
	}
	if code, b := apiJSONCall(t, e, apiRestore, "GET", apiBase+"/download?path="+url.QueryEscape(top)+"&path="+url.QueryEscape(top), ""); code != 200 || b != strings.Repeat("\x07", 3000) {
		t.Fatalf("one file twice: %d %d bytes", code, len(b))
	}
	// Paths of different folders could share a name in the ZIP: refused.
	if code, _ := apiJSONCall(t, e, apiRestore, "GET", apiBase+"/download?path="+url.QueryEscape(docs+"/report.txt")+"&path="+url.QueryEscape(top), ""); code != 400 {
		t.Fatalf("two folders: %d", code)
	}
	if code, _ := apiJSONCall(t, e, apiRestore, "GET", apiBase+"/download?path="+url.QueryEscape(top)+"&path=", ""); code != 400 {
		t.Fatalf("empty second path: %d", code)
	}
	if code, b := apiJSONCall(t, e, apiRestore, "POST", apiBase+"/restore", fmt.Sprintf(`{"paths":["/%s/report.txt"],"target":{"directory":"C:\\Restore"}}`, docs)); code != 202 || !strings.Contains(b, `"kind":"restore"`) {
		t.Fatalf("API restore: %d %s", code, b)
	}
	_, _, page := admin.do("GET", fmt.Sprintf("/runs/%d", runID), nil)
	if !strings.Contains(page, fmt.Sprintf("/runs/%d/files", runID)) {
		t.Error("run page lacks the file browser link")
	}
	_, _, page = admin.do("GET", fmt.Sprintf("/runs/%d/files?path=%s", runID, url.QueryEscape(docs)), nil)
	for _, want := range []string{"report.txt", "deep", `value="` + docs + `/report.txt"`} {
		if !strings.Contains(page, want) {
			t.Errorf("listing lacks %q", want)
		}
	}

	download := func(sel ...string) (*http.Response, []byte) {
		v := url.Values{"path": {docs}, "sel": sel}
		req, _ := http.NewRequest("POST", fmt.Sprintf("%s/runs/%d/files-download", e.ts.URL, runID), strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", e.ts.URL)
		resp, err := admin.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	resp, body := download(docs + "/report.txt")
	if string(body) != "quarterly report" || !strings.Contains(resp.Header.Get("Content-Disposition"), "report.txt") {
		t.Fatalf("single file: %q %s", body, resp.Header.Get("Content-Disposition"))
	}
	resp, body = download(docs)
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil || resp.Header.Get("Content-Type") != "application/zip" {
		t.Fatalf("zip: %v %s", err, resp.Header.Get("Content-Type"))
	}
	names := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		names[f.Name] = string(b)
	}
	if names["docs/report.txt"] != "quarterly report" || names["docs/deep/note.md"] != "a note" {
		t.Fatalf("zip content: %v", names)
	}
	if hasLink {
		// Links are downloaded as the file they point to.
		if names["docs/link-report"] != "quarterly report" {
			t.Errorf("link in zip: %q", names["docs/link-report"])
		}
		if _, body := download(docs + "/link-report"); string(body) != "quarterly report" {
			t.Errorf("link download: %q", body)
		}
	} else {
		t.Log("symbolic links not available here")
	}

	// Restore the ticked file into a folder on the agent.
	_, loc, _ := admin.do("POST", fmt.Sprintf("/runs/%d/files-pick-restore", runID), url.Values{"path": {docs},
		"sel": {docs + "/report.txt"}, "agent_id": {fmt.Sprint(a.ID)}, "mode": {"folder"}, "target": {`D:\Restore`}})
	if !strings.Contains(loc, "msg=") {
		t.Fatalf("pick restore: %s", loc)
	}
	runs, _ := e.store.ListRuns(ctx, server.RunFilter{Limit: 1})
	if want := fsutil.OriginalPath(append(append([]string{}, comps...), "docs", "report.txt")); runs[0].Kind != api.KindRestore || len(runs[0].Paths) != 1 || runs[0].Paths[0] != want {
		t.Fatalf("restore run: %s %v (want %s)", runs[0].Kind, runs[0].Paths, want)
	}
}
