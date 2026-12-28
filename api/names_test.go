package api

import (
	"errors"
	"testing"
)

// A source may be a file's name; what is neither a name nor a full path is
// refused as it was.
func TestASourceMayBeAName(t *testing.T) {
	video := &Video{Height: 720, BitrateKbps: 3000}
	for _, s := range []Source{
		{Path: "media:/movies/a.mkv"}, {Path: "fast:/a: b.mkv"}, {Rendition: "media:/p/hls/v0/playlist.m3u8"},
	} {
		r := Request{Source: s, Video: video, Segment: &Segment{End: 6}}
		if err := r.Normalize(KindSegment); err != nil || r.Source != s {
			t.Errorf("%+v: %v", s, err)
		}
	}
	for _, c := range []struct{ source, rendition, want string }{
		{source: "movies/a.mkv", want: `bad request: path "movies/a.mkv" is not absolute`},
		{source: "media:/a/../b.mkv", want: `bad request: path "media:/a/../b.mkv" is not absolute`},
		{source: "Media:/a.mkv", want: `bad request: path "Media:/a.mkv" is not absolute`},
		{source: "http://host/a.mkv", want: `bad request: path "http://host/a.mkv" is not absolute`},
		{rendition: "media:/a.mkv", want: `bad request: source rendition "media:/a.mkv" is no media playlist (.m3u8)`},
	} {
		r := SubtitleRequest{Source: Source{Path: c.source, Rendition: c.rendition}}
		err := r.Normalize()
		if err == nil || !errors.Is(err, ErrBadRequest) || err.Error() != c.want {
			t.Errorf("%+v: %v, want %s", r.Source, err, c.want)
		}
	}
}
