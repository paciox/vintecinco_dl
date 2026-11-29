package main

import (
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSkoolResumesCompleteStagedVideo(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, ".skool-video-orphan")
	if err := os.MkdirAll(work, 0755); err != nil {
		t.Fatal(err)
	}
	box := func(name string, data []byte) []byte {
		h := make([]byte, 8, 8+len(data))
		binary.BigEndian.PutUint32(h, uint32(len(h)+len(data)))
		copy(h[4:], name)
		return append(h, data...)
	}
	mvhd := make([]byte, 20)
	binary.BigEndian.PutUint32(mvhd[12:], 1000)
	binary.BigEndian.PutUint32(mvhd[16:], 272350)
	data := append(box("ftyp", []byte("mp42")), box("moov", box("mvhd", mvhd))...)
	data = append(data, box("mdat", []byte("video"))...)
	staged := filepath.Join(work, "video.mp4")
	if err := os.WriteFile(staged, data, 0644); err != nil {
		t.Fatal(err)
	}
	export := &skoolLessonExport{dir: dir, previous: make(skoolFiles), files: make(skoolFiles)}
	if name := export.recoverStagedVideo("Week 3", 10*time.Minute); name != "" {
		t.Fatalf("accepted short staged video: %q", name)
	}
	if name := export.recoverStagedVideo("Week 3", 272*time.Second); name != "Week 3.mp4" {
		t.Fatalf("recovered = %q", name)
	}
	if size := export.files["Week 3.mp4"]; size != int64(len(data)) {
		t.Fatalf("incorrect file size: %d", size)
	}
}

func TestVideoProcessIdleTimeout(t *testing.T) {
	t.Setenv("VINTECINCO_TEST_SLEEP_MEDIA", "yes")
	cmd := exec.Command(os.Args[0], "-test.run=^TestVideoProcessHelper$")
	err := (&App{}).runMediaCommand(cmd, nil, 150*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("idle process error = %v", err)
	}
}

func TestVideoProcessClosesInheritedOutput(t *testing.T) {
	t.Setenv("VINTECINCO_TEST_SLEEP_MEDIA", "spawn")
	cmd := exec.Command(os.Args[0], "-test.run=^TestVideoProcessHelper$")
	if err := (&App{}).runMediaCommand(cmd, nil, 0); !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("inherited pipe error = %v", err)
	}
}

func TestVideoProcessHelper(t *testing.T) {
	switch os.Getenv("VINTECINCO_TEST_SLEEP_MEDIA") {
	case "yes":
		time.Sleep(10 * time.Second)
	case "spawn":
		cmd := exec.Command("sleep", "10")
		if runtime.GOOS == "windows" {
			cmd = exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Seconds 10")
		}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Process.Release(); err != nil {
			t.Fatal(err)
		}
	}
}
