package tagger

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.senan.xyz/taglib"
)

// Field names are the ones the Diapason app sends. Each lists the TagLib
// property it is written to, followed by aliases that are also read, and removed
// on write so stale duplicates don't linger.
var textFields = map[string][]string{
	"title":                     {taglib.Title},
	"artists":                   {taglib.Artist},
	"albumArtists":              {taglib.AlbumArtist, "ALBUM ARTIST", "ALBUM_ARTIST"},
	"album":                     {taglib.Album},
	"date":                      {taglib.Date, "YEAR"},
	"genres":                    {taglib.Genre},
	"composers":                 {taglib.Composer},
	"comment":                   {taglib.Comment, "DESCRIPTION"},
	"lyrics":                    {taglib.Lyrics, "UNSYNCEDLYRICS"},
	"musicBrainzRecordingId":    {taglib.MusicBrainzTrackID},
	"musicBrainzReleaseTrackId": {taglib.MusicBrainzReleaseTrackID},
	"musicBrainzReleaseId":      {taglib.MusicBrainzAlbumID},
	"musicBrainzReleaseGroupId": {taglib.MusicBrainzReleaseGroupID},
	"musicBrainzArtistIds":      {taglib.MusicBrainzArtistID},
	"musicBrainzAlbumArtistIds": {taglib.MusicBrainzAlbumArtistID},
	"replayGainTrackGain":       {"REPLAYGAIN_TRACK_GAIN"},
	"replayGainTrackPeak":       {"REPLAYGAIN_TRACK_PEAK"},
	"replayGainAlbumGain":       {"REPLAYGAIN_ALBUM_GAIN"},
	"replayGainAlbumPeak":       {"REPLAYGAIN_ALBUM_PEAK"},
}

var multiValue = map[string]bool{
	"artists": true, "albumArtists": true, "genres": true, "composers": true,
	"musicBrainzArtistIds": true, "musicBrainzAlbumArtistIds": true,
}

// numberPair is a "3 of 12" value, which formats store either as "3/12" in one
// property or as two properties.
type numberPair struct {
	number, total     string
	numberKey         string
	totalKey, altsKey string
}

var numberPairs = []numberPair{
	{"trackNumber", "trackTotal", taglib.TrackNumber, "TRACKTOTAL", "TOTALTRACKS"},
	{"discNumber", "discTotal", taglib.DiscNumber, "DISCTOTAL", "TOTALDISCS"},
}

func knownField(name string) bool {
	if _, ok := textFields[name]; ok {
		return true
	}
	return slices.ContainsFunc(numberPairs, func(p numberPair) bool { return name == p.number || name == p.total })
}

// clean trims values, drops empty ones and the characters TagLib's binding uses
// as separators, and folds single-value fields into one.
func clean(field string, values []string) []string {
	out := []string{}
	for _, v := range values {
		v = strings.TrimSpace(strings.NewReplacer("\x00", "", "\v", "\n").Replace(v))
		if v != "" {
			out = append(out, v)
		}
	}
	if len(out) > 1 && !multiValue[field] {
		return []string{strings.Join(out, " ")}
	}
	return out
}

func first(properties map[string][]string, keys ...string) []string {
	for _, k := range keys {
		if v := properties[k]; len(v) > 0 {
			return v
		}
	}
	return nil
}

func positive(raw string) string {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// usesID3 reports whether TagLib stores the tags of a format as ID3v2.
func usesID3(format string) bool {
	switch format {
	case "mpeg", "aac", "wav", "aiff", "dsf", "dsdiff", "tta":
		return true
	}
	return false
}

// fieldsOf translates the TagLib properties of a file in format into the app's
// fields.
func fieldsOf(format string, properties map[string][]string) map[string][]string {
	out := map[string][]string{}
	set := func(field string, values []string) {
		if v := clean(field, values); len(v) > 0 {
			out[field] = v
		}
	}
	for field, keys := range textFields {
		values := first(properties, keys...)
		// ID3v2.3 taggers (Picard, the app) join several ids with "/".
		if usesID3(format) && multiValue[field] && strings.HasPrefix(field, "musicBrainz") {
			values = strings.FieldsFunc(strings.Join(values, "/"), func(r rune) bool { return r == '/' })
		}
		set(field, values)
	}
	for _, p := range numberPairs {
		var number, total string
		if v := first(properties, p.numberKey); v != nil {
			n, t, _ := strings.Cut(v[0], "/")
			number, total = positive(n), positive(t)
		}
		if v := first(properties, p.totalKey, p.altsKey); v != nil {
			total = positive(v[0])
		}
		set(p.number, []string{number})
		set(p.total, []string{total})
	}
	return out
}

// changesFor builds the TagLib properties that set the named fields to values.
// An empty list removes a property; properties not named are left alone.
func changesFor(format string, current map[string][]string, fields []string, values map[string][]string) map[string][]string {
	changes := map[string][]string{}
	for _, field := range fields {
		for i, key := range textFields[field] {
			if i == 0 {
				v := clean(field, values[field])
				// TagLib doesn't keep the order of several values in ASF (WMA),
				// and "the first artist" matters: keep them as one.
				if format == "asf" && len(v) > 1 {
					v = []string{strings.Join(v, "; ")}
				}
				changes[key] = v
			} else {
				changes[key] = []string{}
			}
		}
	}
	// ID3v2, MP4 and ASF keep number and total in one frame, atom or attribute.
	combined := usesID3(format) || format == "mp4" || format == "asf"
	existing := fieldsOf(format, current)
	for _, p := range numberPairs {
		if !slices.Contains(fields, p.number) && !slices.Contains(fields, p.total) {
			continue
		}
		value := func(field string) string {
			from := existing[field]
			if slices.Contains(fields, field) {
				from = values[field]
			}
			if len(from) == 0 {
				return ""
			}
			return positive(from[0])
		}
		number, total := value(p.number), value(p.total)
		changes[p.numberKey], changes[p.totalKey], changes[p.altsKey] = []string{}, []string{}, []string{}
		if combined {
			if number != "" && total != "" {
				number += "/" + total
			}
		} else if total != "" {
			changes[p.totalKey] = []string{total}
		}
		if number != "" {
			changes[p.numberKey] = []string{number}
		}
	}
	return changes
}

// lostFields names the fields that were meant to hold a value (or to be empty)
// and don't after writing.
func lostFields(fields []string, values, written map[string][]string) []string {
	var lost []string
	for _, field := range fields {
		wanted := clean(field, values[field])
		if _, isText := textFields[field]; !isText && len(wanted) > 0 && positive(wanted[0]) == "" {
			wanted = nil
		}
		if (len(wanted) == 0) != (len(written[field]) == 0) {
			lost = append(lost, field)
		}
	}
	return lost
}

const frontCover = "Front Cover"

type picture struct {
	data []byte
	desc taglib.ImageDesc
}

// isFront treats untyped pictures (MP4 has no picture types) as front covers.
func isFront(format string, d taglib.ImageDesc) bool {
	return format == "mp4" || d.Type == "" || d.Type == frontCover
}

func sniffMime(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG")):
		return "image/png"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:10]) == "WE":
		return "image/webp"
	case bytes.HasPrefix(data, []byte("GIF")):
		return "image/gif"
	}
	return "image/jpeg"
}

// coverOf returns the front cover of the file, or its first picture.
func coverOf(path string, properties taglib.Properties) (data []byte, mime string, err error) {
	if len(properties.Images) == 0 {
		return nil, "", nil
	}
	index := max(0, slices.IndexFunc(properties.Images, func(d taglib.ImageDesc) bool { return isFront(properties.Format, d) }))
	data, err = taglib.ReadImageOptions(path, index)
	if err != nil || len(data) == 0 {
		return nil, "", err
	}
	if mime = properties.Images[index].MIMEType; mime == "" {
		mime = sniffMime(data)
	}
	return data, mime, nil
}

// setCover replaces the front cover with cover, keeping other pictures. A nil
// cover removes every picture.
func setCover(path string, cover []byte) error {
	properties, err := taglib.ReadProperties(path)
	if err != nil {
		return err
	}
	var keep []picture
	if cover != nil {
		keep = []picture{{cover, taglib.ImageDesc{Type: frontCover, MIMEType: sniffMime(cover)}}}
		for i, d := range properties.Images {
			if isFront(properties.Format, d) {
				continue
			}
			data, err := taglib.ReadImageOptions(path, i)
			if err != nil {
				return err
			}
			keep = append(keep, picture{data, d})
		}
	}
	for i := len(properties.Images) - 1; i >= 0; i-- {
		if err := taglib.WriteImageOptions(path, nil, i, "", "", ""); err != nil {
			return fmt.Errorf("remove picture: %w", err)
		}
	}
	for i, p := range keep {
		if err := taglib.WriteImageOptions(path, p.data, i, p.desc.Type, p.desc.Description, p.desc.MIMEType); err != nil {
			return fmt.Errorf("write picture: %w", err)
		}
	}
	return nil
}
