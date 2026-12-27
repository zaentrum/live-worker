package ffx

/*
#cgo pkg-config: libavformat libavutil
#include <libavformat/avformat.h>

static int ffx_io_error(AVFormatContext *s) { return s->pb ? s->pb->error : 0; }
*/
import "C"

import "github.com/asticode/go-astiav"

// IOError is the error reading an input's bytes met, nil without one; the end
// of the file is none. The libraries do not hand every such error on: a
// demuxer may give a failed read as the end of the file, or go on to it.
func IOError(fc *astiav.FormatContext) error {
	return cerr(C.ffx_io_error((*C.AVFormatContext)(ptr(fc))), "read")
}
