package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKajabiLogoutRemovesOnlyItsBrowserProfile(t *testing.T) {
	root := t.TempDir()
	const first = "https://first.example.com"
	const second = "https://second.example.com"
	for _, origin := range []string{first, second} {
		profile := kajabiBrowserProfile(root, origin)
		if err := os.Mkdir(profile, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(profile, "session"), []byte("test session"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	lastSite := filepath.Join(root, "last-site.txt")
	if err := os.WriteFile(lastSite, []byte(first), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := kajabiRemoveBrowserProfile(root, first); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(kajabiBrowserProfile(root, first)); !os.IsNotExist(err) {
		t.Errorf("signed-out profile still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(kajabiBrowserProfile(root, second), "session")); err != nil {
		t.Errorf("unrelated site's profile was changed: %v", err)
	}
	if data, err := os.ReadFile(lastSite); err != nil || string(data) != first {
		t.Errorf("website address = %q, err = %v", data, err)
	}
}

func TestKajabiSyllabusRoot(t *testing.T) {
	const origin = "https://courses.example.com"
	const numeric = "/products/2149142046"
	const slug = "/products/phase-2"
	const canonical = "https://school.example.org"
	session := &kajabiWebSession{origin: origin}
	for _, tc := range []struct {
		name, root, want string
		outline          []kajabiWebLink
	}{
		{"numeric product with a slugged syllabus", numeric, slug, []kajabiWebLink{
			{URL: origin + slug + "/categories/1/posts/2"},
			{URL: origin + slug + "/posts/3"},
		}},
		{"multiple syllabus products", numeric, numeric, []kajabiWebLink{
			{URL: origin + slug + "/posts/2"},
			{URL: origin + "/products/another-course/posts/3"},
		}},
		{"another website", numeric, numeric, []kajabiWebLink{
			{URL: "https://external.example.com" + slug + "/posts/2"},
		}},
		{"canonical custom domain", numeric, slug, []kajabiWebLink{
			{URL: canonical + slug + "/categories/1/posts/2"},
			{URL: origin + slug + "/posts/3"},
		}},
		{"existing slug", slug, slug, []kajabiWebLink{
			{URL: origin + "/products/another-course/posts/3"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page := kajabiWebPage{CanonicalURL: canonical + numeric, Outline: tc.outline}
			if got := session.syllabusRoot(tc.root, page); got != tc.want {
				t.Errorf("syllabusRoot = %q, want %q", got, tc.want)
			}
		})
	}
}
