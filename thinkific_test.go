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
		{"valid", "%PDF-1.7\nexample", true, true},
		{"HTML error page", "<html>Sign in</html>", true, false},
		{"download disabled", "%PDF-1.7\nexample", false, false},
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
