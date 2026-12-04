package tagger

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// audioOf hashes the decoded audio, which no tag change may alter.
func audioOf(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-v", "error", "-i", path, "-map", "0:a", "-f", "md5", "-").Output()
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return string(out)
}

func sample(suffix string, n int) map[string][]string {
	digits := string(rune('0' + n))
	out := map[string][]string{
		"trackNumber": {digits}, "trackTotal": {"1" + digits},
		"discNumber": {digits}, "discTotal": {"2" + digits},
		"date": {"200" + digits + "-0" + digits + "-1" + digits},
	}
	for field := range textFields {
		switch {
		case field == "date":
		case multiValue[field]:
			out[field] = []string{field + " a " + suffix, field + " é " + suffix}
		default:
			out[field] = []string{field + " " + suffix}
		}
	}
	return out
}

func TestEveryFormatKeepsTagsCoverAndAudio(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg makes the test files and is not installed")
	}
	var cover bytes.Buffer
	if err := jpeg.Encode(&cover, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	formats := []struct{ name, codec string }{
		{"a.mp3", "libmp3lame"}, {"a.mp2", "mp2"}, {"a.aac", "aac"}, {"a.m4a", "aac"}, {"a.alac.m4a", "alac"},
		{"a.flac", "flac"}, {"a.ogg", "vorbis"}, {"a.opus", "libopus"},
		{"a.wav", "pcm_s16le"}, {"a.aiff", "pcm_s16be"}, {"a.wma", "wmav2"}, {"a.wv", "wavpack"}, {"a.tta", "tta"},
	}
	for _, format := range formats {
		t.Run(format.name, func(t *testing.T) {
			library := t.TempDir()
			path := filepath.Join(library, format.name)
			make := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1",
				"-ac", "2", "-ar", "48000", "-c:a", format.codec, "-strict", "-2", path)
			if out, err := make.CombinedOutput(); err != nil {
				t.Skipf("this ffmpeg can't make %s: %s", format.name, strings.TrimSpace(string(out)))
			}
			audio := audioOf(t, path)
			tg, err := Open(Config{Libraries: []string{library}, BackupDir: t.TempDir(), KeepBackups: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			read, err := tg.Read(ctx, ReadRequest{Ref: "0:" + format.name})
			if err != nil {
				t.Fatal(err)
			}

			write := func(values map[string][]string, change *CoverChange) {
				t.Helper()
				var fields []string
				for f := range values {
					fields = append(fields, f)
				}
				slices.Sort(fields)
				read, err = tg.Write(ctx, WriteRequest{
					Ref: "0:" + format.name, Version: read["version"].(string), Fields: fields, Tags: values, Cover: change,
				})
				if err != nil {
					t.Fatal(err)
				}
			}

			// Twice, so values are replaced and not only added.
			sample := func(suffix string, n int) map[string][]string {
				out := sample(suffix, n)
				// WMA has nowhere to keep ReplayGain through TagLib.
				if filepath.Ext(format.name) == ".wma" {
					for field, values := range out {
						out[field] = []string{strings.Join(values, "; ")}
					}
					maps.DeleteFunc(out, func(field string, _ []string) bool { return strings.HasPrefix(field, "replayGain") })
				}
				return out
			}

			write(sample("first", 1), &CoverChange{Action: "replace", Data: cover.Bytes()})
			want := sample("second", 2)
			write(want, &CoverChange{Action: "replace", Data: cover.Bytes()})
			if got := read["tags"].(map[string][]string); !reflect.DeepEqual(got, want) {
				for field := range want {
					if !reflect.DeepEqual(got[field], want[field]) {
						t.Errorf("%s: got %q want %q", field, got[field], want[field])
					}
				}
			}
			if _, ok := read["cover"]; !ok {
				t.Error("the cover was not kept")
			}

			empty := map[string][]string{}
			for field := range want {
				empty[field] = nil
			}
			write(empty, &CoverChange{Action: "remove"})
			if got := read["tags"].(map[string][]string); len(got) != 0 {
				t.Errorf("not cleared: %q", got)
			}
			if _, ok := read["cover"]; ok {
				t.Error("the cover was not removed")
			}
			if audioOf(t, path) != audio {
				t.Error("the audio changed")
			}
			if left, _ := os.ReadDir(library); len(left) != 1 {
				t.Errorf("work files left behind: %v", left)
			}
		})
	}
}
