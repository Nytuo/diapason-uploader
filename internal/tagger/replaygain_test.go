package tagger

import (
	"context"
	"math"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestReplayGain(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg measures loudness and is not installed")
	}
	library := t.TempDir()
	for name, source := range map[string]string{
		"loud.flac":   "sine=frequency=1000:duration=3,volume=4",
		"quiet.flac":  "sine=frequency=1000:duration=3",
		"silent.flac": "anullsrc=duration=3",
	} {
		make := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", source, filepath.Join(library, name))
		if out, err := make.CombinedOutput(); err != nil {
			t.Fatalf("%s: %s", name, out)
		}
	}
	tg, err := Open(Config{Libraries: []string{library}, BackupDir: t.TempDir(), KeepBackups: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tg.ReplayGain(context.Background(), ReplayGainRequest{
		Refs: []string{"0:loud.flac", "0:quiet.flac", "0:silent.flac"}, Album: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	tracks := out["tracks"].([]map[string]string)
	gain := func(values map[string]string) float64 {
		v, err := strconv.ParseFloat(strings.TrimSuffix(values["gain"], " dB"), 64)
		if err != nil {
			t.Fatalf("gain of %v: %v", values, err)
		}
		return v
	}
	// Four times the amplitude is 12 dB louder.
	if d := gain(tracks[1]) - gain(tracks[0]); math.Abs(d-12.04) > 0.2 {
		t.Errorf("gains %v and %v differ by %.2f dB", tracks[0], tracks[1], d)
	}
	if tracks[2] != nil {
		t.Errorf("silence got %v", tracks[2])
	}
	album := out["album"].(map[string]string)
	if g := gain(album); g < gain(tracks[0])-0.1 || g > gain(tracks[1])+0.1 {
		t.Errorf("album gain %v outside its tracks %v", album, tracks)
	}
	if album["peak"] != tracks[0]["peak"] {
		t.Errorf("album peak %s, loudest track %s", album["peak"], tracks[0]["peak"])
	}
	if _, err := tg.ReplayGain(context.Background(), ReplayGainRequest{Refs: []string{"0:../x.flac"}}); err == nil {
		t.Error("a path outside the library was measured")
	}
}
