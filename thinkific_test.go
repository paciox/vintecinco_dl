package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestThinkificDownloadPDF(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		downloadable  bool
		wantPDF       bool
	}{
		{"valid", "%PDF-1.7\nexample\n%%EOF\n", true, true},
		{"partial", "%PDF-1.7\nexample", true, false},
		{"HTML error page", "<html>Sign in</html>", true, false},
		{"download disabled", "%PDF-1.7\nexample\n%%EOF\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var downloads int
			mux := http.NewServeMux()
			mux.HandleFunc("/api/course_player/v2/pdfs/123", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"pdf":{"url":"/document","downloadable":%t}}`, tc.downloadable)
			})
			mux.HandleFunc("/document", func(w http.ResponseWriter, r *http.Request) {
				downloads++
				fmt.Fprint(w, tc.payload)
			})
			server := httptest.NewServer(mux)
			defer server.Close()

			app := &App{thinkific: ThinkificState{baseURL: server.URL}}
			dest := filepath.Join(t.TempDir(), "lesson.pdf")
			err := app.thinkificDownloadPDF(123, dest, nil)
			if (err == nil) != tc.wantPDF {
				t.Fatalf("download error = %v, want PDF = %t", err, tc.wantPDF)
			}
			if tc.wantPDF {
				if data, err := os.ReadFile(dest); err != nil || string(data) != tc.payload {
					t.Fatalf("saved PDF = %q, error = %v", data, err)
				}
				if err := app.thinkificDownloadPDF(123, dest, nil); err != nil {
					t.Fatal(err)
				}
				if downloads != 1 {
					t.Fatalf("downloaded %d times when resuming", downloads)
				}
			} else if _, err := os.Stat(dest); !os.IsNotExist(err) {
				t.Fatalf("failed PDF was saved, stat error = %v", err)
			}
			if !tc.downloadable && downloads != 0 {
				t.Fatal("downloaded a PDF that Thinkific marked unavailable")
			}
		})
	}
}

func TestThinkificStatusesFollowDownloadFolder(t *testing.T) {
	root := t.TempDir()
	platform := filepath.Join(root, "Thinkific")
	chosen := filepath.Join(t.TempDir(), "other")
	for name, marker := range map[string]string{"Old course": "done", "New course": thinkificCompleteVersion} {
		dir := filepath.Join(platform, name)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".complete"), []byte(marker), 0644); err != nil {
			t.Fatal(err)
		}
	}
	app := &App{
		activePlatform: "thinkific",
		thinkific: ThinkificState{courses: []ThinkificCourse{
			{FolderName: "Old course"}, {FolderName: "New course"}, {FolderName: "Missing"},
		}},
	}
	for _, tc := range []struct {
		dir  string
		want string
	}{
		{chosen, "[none none none]"},
		{root, "[partial complete none]"},
		{platform, "[partial complete none]"},
	} {
		app.downloadDir = tc.dir
		if got := fmt.Sprint(app.GetCourseDownloadStatuses([]int{0, 1, 2})); got != tc.want {
			t.Errorf("statuses for %q = %s, want %s", tc.dir, got, tc.want)
		}
	}
}

func TestThinkificDetectsTruncatedMP4(t *testing.T) {
	complete := []byte("\x00\x00\x00\x0cftypmp42\x00\x00\x00\x0cmoovdata\x00\x00\x00\x0cmdatdata")
	for _, tc := range []struct {
		name  string
		data  []byte
		valid bool
	}{
		{"complete", complete, true},
		{"truncated", complete[:len(complete)-1], false},
		{"missing media", complete[:24], false},
		{"empty", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "lesson.mp4")
			if err := os.WriteFile(path, tc.data, 0644); err != nil {
				t.Fatal(err)
			}
			if got := thinkificIsMP4(path); got != tc.valid {
				t.Fatalf("thinkificIsMP4 = %t, want %t", got, tc.valid)
			}
		})
	}
}
