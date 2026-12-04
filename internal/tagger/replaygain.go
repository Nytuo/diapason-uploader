package tagger

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

const (
	// ReplayGain 2.0 brings everything to this loudness.
	referenceLUFS = -18.0
	// What ebur128 reports when it heard nothing.
	silenceLUFS  = -69.9
	maxRGTracks  = 200
	meterOptions = "ebur128=peak=sample:framelog=verbose"
)

var (
	integratedLine = regexp.MustCompile(`I:\s+(-?[0-9.]+) LUFS`)
	peakLine       = regexp.MustCompile(`Peak:\s+(-?[0-9.]+|-inf) dBFS`)
)

// ReplayGainRequest asks for the loudness of files; Album also measures them
// played one after the other.
type ReplayGainRequest struct {
	Refs  []string `json:"refs"`
	Album bool     `json:"album"`
}

type loudness struct{ lufs, peak float64 }

func (l loudness) values() map[string]string {
	return map[string]string{
		"gain": fmt.Sprintf("%.2f dB", referenceLUFS-l.lufs),
		"peak": fmt.Sprintf("%.6f", l.peak),
	}
}

// ReplayGain measures files without changing them: writing the result is an
// ordinary Write.
func (t *Tagger) ReplayGain(ctx context.Context, r ReplayGainRequest) (map[string]any, error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, refuse(http.StatusNotImplemented, "ffmpeg_missing", "ReplayGain needs ffmpeg on the sidecar's machine")
	}
	if len(r.Refs) == 0 || len(r.Refs) > maxRGTracks {
		return nil, refuse(http.StatusBadRequest, "bad_request", fmt.Sprintf("Between 1 and %d files are needed", maxRGTracks))
	}
	paths := make([]string, len(r.Refs))
	for i, ref := range r.Refs {
		if paths[i], err = t.resolve(ref); err != nil {
			return nil, err
		}
	}
	// Decoding is heavy: one analysis at a time, without holding up reads and writes.
	t.analysis.Lock()
	defer t.analysis.Unlock()

	tracks := make([]map[string]string, len(paths))
	albumPeak := 0.0
	for i, path := range paths {
		measured, err := measure(ctx, ffmpeg, []string{path})
		if err != nil {
			return nil, err
		}
		if measured != nil {
			tracks[i] = measured.values()
			albumPeak = math.Max(albumPeak, measured.peak)
		}
	}
	out := map[string]any{"tracks": tracks}
	if r.Album {
		whole, err := measure(ctx, ffmpeg, paths)
		if err != nil {
			return nil, err
		}
		if whole != nil {
			// Resampling for the joined measure moves peaks; the tracks' own are exact.
			whole.peak = albumPeak
			out["album"] = whole.values()
		}
	}
	return out, nil
}

// measure returns the loudness of the files joined, or nil for silence.
func measure(ctx context.Context, ffmpeg string, paths []string) (*loudness, error) {
	args := []string{"-nostdin", "-hide_banner", "-nostats"}
	for _, path := range paths {
		args = append(args, "-protocol_whitelist", "file,pipe", "-i", "file:"+path)
	}
	if len(paths) == 1 {
		args = append(args, "-map", "0:a:0", "-af", meterOptions)
	} else {
		var graph, joined strings.Builder
		for i := range paths {
			fmt.Fprintf(&graph, "[%d:a:0]aformat=sample_rates=48000:channel_layouts=stereo[a%d];", i, i)
			fmt.Fprintf(&joined, "[a%d]", i)
		}
		fmt.Fprintf(&graph, "%sconcat=n=%d:v=0:a=1,%s[out]", joined.String(), len(paths), meterOptions)
		args = append(args, "-filter_complex", graph.String(), "-map", "[out]")
	}
	log, err := exec.CommandContext(ctx, ffmpeg, append(args, "-f", "null", "-")...).CombinedOutput()
	if err != nil {
		return nil, refuse(http.StatusUnprocessableEntity, "unreadable_audio", "ffmpeg couldn't decode the audio")
	}
	return parseLoudness(string(log))
}

func parseLoudness(log string) (*loudness, error) {
	_, summary, found := strings.Cut(log, "Summary:")
	integrated, peak := integratedLine.FindStringSubmatch(summary), peakLine.FindStringSubmatch(summary)
	if !found || integrated == nil || peak == nil {
		return nil, refuse(http.StatusUnprocessableEntity, "unreadable_audio", "ffmpeg reported no loudness")
	}
	lufs, err := strconv.ParseFloat(integrated[1], 64)
	if err != nil {
		return nil, err
	}
	if lufs <= silenceLUFS || peak[1] == "-inf" {
		return nil, nil
	}
	dbfs, err := strconv.ParseFloat(peak[1], 64)
	if err != nil {
		return nil, err
	}
	return &loudness{lufs: lufs, peak: math.Pow(10, dbfs/20)}, nil
}
