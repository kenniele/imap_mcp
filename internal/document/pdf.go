package document

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var errPDFUnavailable = errors.New("PDF support requires Poppler utilities and, on Linux, prlimit")

func readPDF(ctx context.Context, data []byte, view string, out *Page) error {
	if !bytes.Contains(data[:min(len(data), 1024)], []byte("%PDF-")) {
		return errInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	info, err := poppler(ctx, data, 128<<10, "pdfinfo", "-")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(info), "\n") {
		if value, ok := strings.CutPrefix(line, "Pages:"); ok {
			out.Pages, err = strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return errInvalid
			}
		}
	}
	if out.Pages < 1 {
		return errInvalid
	}
	if out.Page > out.Pages {
		return ErrPage
	}
	n := strconv.Itoa(out.Page)
	if view == "image" {
		out.Image, err = poppler(ctx, data, 4<<20, "pdftoppm", "-f", n, "-l", n, "-scale-to", "1800", "-singlefile", "-jpeg", "-")
		return err
	}
	text, err := poppler(ctx, data, 2<<20, "pdftotext", "-f", n, "-l", n, "-layout", "-enc", "UTF-8", "-nopgbrk", "-", "-")
	if err != nil {
		return err
	}
	if !utf8.Valid(text) {
		return errInvalid
	}
	out.Text = strings.TrimRight(string(text), "\n\r\f")
	if strings.TrimSpace(out.Text) == "" {
		out.Text = ""
		out.Warning = "No extractable text on this page. Use view=image to inspect it visually."
	}
	return nil
}

// Pass only bytes and fixed flags, never paths, credentials or filenames from
// the message. Keep provider metadata, stderr and process errors out of logs.
func poppler(ctx context.Context, data []byte, limit int64, tool string, args ...string) ([]byte, error) {
	path, err := exec.LookPath(tool)
	if err != nil {
		return nil, errPDFUnavailable
	}
	if runtime.GOOS == "linux" {
		args = append([]string{"--as=402653184", "--cpu=8", "--core=0", "--fsize=0", "--", path}, args...)
		path, err = exec.LookPath("prlimit")
		if err != nil {
			return nil, errPDFUnavailable
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = []string{"LC_ALL=C", "HOME=/nonexistent", "XDG_CACHE_HOME=/nonexistent"}
	cmd.Dir = "/"
	cmd.Stdin = bytes.NewReader(data)
	r, err := cmd.StdoutPipe()
	if err != nil {
		return nil, errPDFUnavailable
	}
	if err = cmd.Start(); err != nil {
		return nil, errPDFUnavailable
	}
	out, readErr := io.ReadAll(io.LimitReader(r, limit+1))
	if readErr != nil || int64(len(out)) > limit {
		cancel()
	}
	err = cmd.Wait()
	if int64(len(out)) > limit {
		return nil, errLimit
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if readErr != nil || err != nil {
		return nil, errInvalid
	}
	return out, nil
}
