package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSkoolBackupStatusChecksManifest(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, ".complete")
	if err := os.WriteFile(marker, []byte("done"), 0644); err != nil {
		t.Fatal(err)
	}
	if status := skoolBackupStatus(dir); status != "partial" {
		t.Fatalf("legacy status = %s", status)
	}
	file := "description.html"
	if err := skoolWrite(filepath.Join(dir, file), []byte("full lesson")); err != nil {
		t.Fatal(err)
	}
	if err := skoolWriteFiles(dir, skoolFiles{file: 11}); err != nil {
		t.Fatal(err)
	}
	if err := skoolWrite(marker, []byte(skoolCompleteVersion)); err != nil {
		t.Fatal(err)
	}
	if status := skoolBackupStatus(dir); status != "complete" {
		t.Fatalf("verified status = %s", status)
	}
	if err := skoolWrite(filepath.Join(dir, file), []byte("full")); err != nil {
		t.Fatal(err)
	}
	if status := skoolBackupStatus(dir); status != "partial" {
		t.Fatalf("truncated status = %s", status)
	}
	if err := os.Remove(filepath.Join(dir, file)); err != nil {
		t.Fatal(err)
	}
	if status := skoolBackupStatus(dir); status != "partial" {
		t.Fatalf("missing file status = %s", status)
	}
}

func TestSkoolAssetResumeReusesAndRepairsPDF(t *testing.T) {
	const data = "%PDF-1.7\nfixture\n%%EOF\n"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(data))
	}))
	defer server.Close()
	dir := t.TempDir()
	asset := server.URL + "/example.pdf"
	export := skoolLessonExport{app: &App{}, dir: dir, previous: skoolReadFiles(dir), files: make(skoolFiles)}
	saved := export.saveAsset(asset, "Guide", "", "", false)
	if len(export.failed) != 0 || !strings.HasPrefix(saved, "assets/") {
		t.Fatalf("initial download = %q, errors = %v", saved, export.failed)
	}
	export.previous = skoolReadFiles(dir)
	export.saveAsset(asset, "Guide", "", "", false)
	if got := requests.Load(); got != 1 {
		t.Fatalf("valid file was downloaded again: %d requests", got)
	}
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(saved)), []byte("%PDF-1.7\nfixture"), 0644); err != nil {
		t.Fatal(err)
	}
	export.saveAsset(asset, "Guide", "", "", false)
	if got := requests.Load(); got != 2 {
		t.Fatalf("truncated file was not repaired: %d requests", got)
	}
	if content, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(saved))); err != nil || string(content) != data {
		t.Fatalf("repaired file = %q, error = %v", content, err)
	}
}

func TestSkoolCommentsPaginationAndReplies(t *testing.T) {
	const cursor = "1795968377323198000"
	comment := func(id, text string, replies ...interface{}) map[string]interface{} {
		return map[string]interface{}{
			"post":     map[string]interface{}{"id": id, "metadata": map[string]interface{}{"content": text}},
			"children": replies,
		}
	}
	first := comment("first", "First comment", comment("reply", "A reply"))
	second := comment("second", "Second page comment")
	calls := 0
	read := func(address string, classroom bool) (map[string]interface{}, error) {
		u, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		calls++
		if classroom || u.Query().Get("group-id") != "group" {
			t.Fatalf("unexpected comment endpoint %s", address)
		}
		if calls == 1 {
			return map[string]interface{}{"last": cursor, "post_tree": map[string]interface{}{"children": []interface{}{first}}}, nil
		}
		if u.Query().Get("created-gt") != cursor || calls != 2 {
			t.Fatalf("unexpected pagination request %s", address)
		}
		return map[string]interface{}{"last": "0", "post_tree": map[string]interface{}{"children": []interface{}{second, first}}}, nil
	}
	export := skoolLessonExport{}
	var page strings.Builder
	seen := make(map[string]bool)
	if err := skoolReadComments("post", "group", read, func() bool { return false }, func(node map[string]interface{}) {
		export.renderComment(&page, node, seen)
	}); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"First comment", "A reply", "Second page comment"} {
		if strings.Count(page.String(), text) != 1 {
			t.Fatalf("found the wrong count of %q in %s", text, page.String())
		}
	}
}

func TestSkoolPlainLinksKeepOrdinaryWebLinks(t *testing.T) {
	export := skoolLessonExport{}
	html := export.renderDescription("See https://example.com/guide, then continue.")
	if !strings.Contains(html, "\"https://example.com/guide\"") || !strings.Contains(html, "</a>, then continue.") {
		t.Fatalf("incorrect inline link: %s", html)
	}
}

func TestSkoolPlaybackURLUsesProvidedPlaybackID(t *testing.T) {
	for _, tc := range []struct {
		video map[string]interface{}
		want  string
	}{
		{map[string]interface{}{"playbackId": "example"}, "https://stream.mux.com/example.m3u8"},
		{map[string]interface{}{"playbackId": "example", "playbackToken": "a+b"}, "https://stream.mux.com/example.m3u8?token=a%2Bb"},
		{map[string]interface{}{"playbackId": "example", "drmToken": "present"}, ""},
		{nil, ""},
	} {
		if got := skoolPlaybackURL(tc.video); got != tc.want {
			t.Errorf("playback URL = %q, want %q", got, tc.want)
		}
	}
}

func TestSkoolVideoFailureKeepsProviderSecretsOutOfReport(t *testing.T) {
	message := skoolVideoFailure(errors.New("ERROR: unable to download fragment: HTTP Error 403: Forbidden https://example.invalid/?token=secret"))
	if strings.Contains(message, "token") || !strings.Contains(message, "HTTP 403") {
		t.Fatalf("unexpected report message: %s", message)
	}
}

func TestSkoolHLSFallbackHonorsProviderDenials(t *testing.T) {
	target, err := url.Parse("https://stream.mux.com/example.m3u8?token=example")
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"HTTP Error 403", "DRM protected", "HTTP Error 429", "login required", "cancelled"} {
		if skoolCanRetryHLS(target, errors.New(message)) {
			t.Errorf("retried after %s", message)
		}
	}
	if !skoolCanRetryHLS(target, errors.New("no video formats")) {
		t.Fatal("the regular Skool HLS stream should be eligible")
	}
	target.Host = "example.invalid"
	if skoolCanRetryHLS(target, errors.New("no video formats")) {
		t.Fatal("unrelated providers should not use the Skool HLS fallback")
	}
}

func TestSkoolProgressCountsMediaOnlyOnce(t *testing.T) {
	dir := t.TempDir()
	var phases []string
	export := skoolLessonExport{dir: dir, files: make(skoolFiles), onActivity: func(phase string) {
		phases = append(phases, phase)
	}}
	for _, name := range []string{"existing.pdf", "downloaded.pdf"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("test"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	export.recordMedia("existing.pdf", true)
	export.recordMedia("existing.pdf", true)
	export.recordMedia("missing.pdf", true)
	export.recordMedia("downloaded.pdf", false)
	if got := strings.Join(phases, ","); got != "reused,saved" {
		t.Fatalf("media events = %s", got)
	}
}

func TestSkoolResumeRecoversTrailingDotVideo(t *testing.T) {
	root := t.TempDir()
	title := "Example lesson."
	name := skoolLessonFolderName("02 - " + title)
	if name != "02 - Example lesson" {
		t.Fatalf("portable name = %q", name)
	}
	dir := filepath.Join(root, name)
	legacy := dir + "#"
	for _, folder := range []string{dir, legacy} {
		if err := os.MkdirAll(folder, 0755); err != nil {
			t.Fatal(err)
		}
	}
	video := "Example lesson..mp4"
	data := []byte("\x00\x00\x00\x0cftypmp42\x00\x00\x00\x0cmoovdata\x00\x00\x00\x0cmdatdata")
	source := filepath.Join(legacy, video)
	if err := os.WriteFile(source, data, 0644); err != nil {
		t.Fatal(err)
	}
	var reused int
	export := skoolLessonExport{dir: dir, previous: make(skoolFiles), files: make(skoolFiles), onActivity: func(phase string) {
		if phase == "reused" {
			reused++
		}
	}}
	if got := export.existingVideo(title, true); got != video || reused != 1 {
		t.Fatalf("recovered = %q, reused = %d, errors = %v", got, reused, export.failed)
	}
	for _, path := range []string{source, filepath.Join(dir, video)} {
		if !skoolValidAsset(path, ".mp4", int64(len(data))) {
			t.Fatalf("missing or invalid file: %s", path)
		}
	}
}
