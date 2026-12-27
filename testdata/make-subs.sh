#!/usr/bin/env bash
# make-subs.sh - testdata/subs.mkv, the title the subtitle tests read by its
# index: 150 s of black pictures at one a second with a keyframe every 10 s,
# and three text subtitle tracks: SubRip (with a cue that shows for 100 s,
# two cues at one time and a stretch of 40 s without one), ASS, and SubRip
# compressed (zlib). It is muxed by mkvmerge, which writes what the index is
# proven complete by: the statistics of each track.
# Needs an ffmpeg with libx264, and mkvmerge (MKVToolNix).
#
#   testdata/make-subs.sh
set -euo pipefail
cd "$(dirname "$0")"
FF=${FFMPEG:-ffmpeg}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

"$FF" -hide_banner -loglevel error -y -f lavfi -i "color=c=black:size=64x36:rate=1:duration=150" \
	-c:v libx264 -preset veryslow -g 10 -x264-params scenecut=0 -pix_fmt yuv420p "$work/pictures.mkv"

# srt START END TEXT, the times in whole seconds, appended to FILE.
n=0
srt() {
	n=$((n + 1))
	printf '%d\n%02d:%02d:%02d,%03d --> %02d:%02d:%02d,%03d\n%b\n\n' "$n" \
		0 $(($2 / 60)) $(($2 % 60)) $((n * 7 % 1000)) 0 $(($3 / 60)) $(($3 % 60)) 250 "$4" >>"$work/$1"
}
srt a.srt 1 3 'First <i>line</i> & more'
srt a.srt 10 110 'A sign that stays'
srt a.srt 20 22 'Second'
srt a.srt 31 33 'One of two'
srt a.srt 31 34 'Two of two'
for t in 36 38 40 42 44; do srt a.srt "$t" $((t + 1)) "Close together $t"; done
srt a.srt 90 92 'After a long pause\ntwo rows'
srt a.srt 95 97 'Third'
srt a.srt 120 122 'Fourth'
srt a.srt 140 142 'Last'
n=0
for t in 2 9 16 23 30 37 44 51 58 65 72 79 86 93 100 107 114 121 128 135; do
	srt c.srt "$t" $((t + 3)) "Zeile bei Sekunde $t, lang genug, lang genug, lang genug"
done
cat >"$work/b.ass" <<'EOF'
[Script Info]
ScriptType: v4.00+
PlayResX: 256
PlayResY: 144

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Arial,16,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,1,0,2,10,10,10,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:02.00,0:00:04.00,Default,,0,0,0,,{\an8}Top {\i1}styled{\i0} text\Nsecond row
Dialogue: 0,0:00:33.00,0:00:35.00,Default,,0,0,0,,Plain, with commas, in it
Dialogue: 0,0:01:01.00,0:01:03.00,Default,,0,0,0,,In the pause
Dialogue: 0,0:02:10.00,0:02:12.00,Default,,0,0,0,,Near the end
EOF

mkvmerge -q -o subs.mkv --cluster-length 4000ms "$work/pictures.mkv" \
	--language 0:eng "$work/a.srt" --language 0:deu "$work/b.ass" \
	--language 0:ger --compression 0:zlib "$work/c.srt"
ls -l subs.mkv
