package runtime

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/docker/docker/pkg/stdcopy"
)

// multiplexed builds a stream framed the way the Docker API sends non-TTY output.
func multiplexed(t *testing.T, chunks ...[2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	out := stdcopy.NewStdWriter(&buf, stdcopy.Stdout)
	errw := stdcopy.NewStdWriter(&buf, stdcopy.Stderr)
	for _, c := range chunks {
		w := out
		if c[0] == "err" {
			w = errw
		}
		if _, err := w.Write([]byte(c[1])); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func TestCopyStreamDemultiplexesEveryFrame(t *testing.T) {
	src := multiplexed(t, [2]string{"out", "line 1\n"}, [2]string{"err", "oops\n"}, [2]string{"out", "line 2\n"})

	var stdout, stderr bytes.Buffer
	if err := CopyStream(&stdout, &stderr, bytes.NewReader(src), false); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "line 1\nline 2\n" {
		t.Errorf("stdout = %q", stdout.String())
	}
	if stderr.String() != "oops\n" {
		t.Errorf("stderr = %q", stderr.String())
	}
	for _, b := range stdout.Bytes() {
		if b < 0x09 {
			t.Fatalf("stdout still contains frame header bytes: %q", stdout.String())
		}
	}
}

func TestCopyStreamSameWriterInterleaves(t *testing.T) {
	src := multiplexed(t, [2]string{"out", "a\n"}, [2]string{"err", "b\n"}, [2]string{"out", "c\n"})
	var both bytes.Buffer
	if err := CopyStream(&both, &both, bytes.NewReader(src), false); err != nil {
		t.Fatal(err)
	}
	if both.String() != "a\nb\nc\n" {
		t.Errorf("combined = %q, want a b c in order", both.String())
	}
}

func TestCopyStreamTTYIsRaw(t *testing.T) {
	var out bytes.Buffer
	if err := CopyStream(&out, io.Discard, strings.NewReader("\x1b[1mraw\x1b[0m"), true); err != nil {
		t.Fatal(err)
	}
	if out.String() != "\x1b[1mraw\x1b[0m" {
		t.Errorf("tty output = %q, want unchanged", out.String())
	}
}

type closeTracker struct {
	io.Reader
	closed bool
}

func (c *closeTracker) Close() error { c.closed = true; return nil }

func TestDemuxLogs(t *testing.T) {
	src := &closeTracker{Reader: bytes.NewReader(multiplexed(t, [2]string{"out", "hello\n"}, [2]string{"err", "world\n"}))}
	rc := DemuxLogs(src)
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello\nworld\n" {
		t.Errorf("logs = %q", got)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if !src.closed {
		t.Error("closing the demuxed logs must close the underlying stream (stops follow)")
	}
}
