package runtime

import (
	"io"

	"github.com/docker/docker/pkg/stdcopy"
)

// CopyStream copies an attached exec or log stream to stdout and stderr.
//
// Without a TTY the Docker/Podman API multiplexes both streams into frames
// with an 8-byte header; those frames are decoded so callers get plain text.
// With a TTY the stream is raw and copied as is.
func CopyStream(stdout, stderr io.Writer, src io.Reader, tty bool) error {
	if tty {
		_, err := io.Copy(stdout, src)
		return err
	}
	_, err := stdcopy.StdCopy(stdout, stderr, src)
	return err
}

// DemuxLogs turns a multiplexed (non-TTY) container log stream into plain
// text, interleaving stdout and stderr. Closing the result closes src, which
// also stops a followed stream.
func DemuxLogs(src io.ReadCloser) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		_, err := stdcopy.StdCopy(pw, pw, src)
		_ = pw.CloseWithError(err)
	}()
	return &demuxedLogs{PipeReader: pr, src: src}
}

type demuxedLogs struct {
	*io.PipeReader
	src io.ReadCloser
}

func (d *demuxedLogs) Close() error {
	_ = d.PipeReader.Close()
	return d.src.Close()
}
