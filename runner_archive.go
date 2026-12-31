package main

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

const (
	maxArchive = 256 << 20
	maxFile    = 32 << 20
	maxPrompt  = 2 << 20
	maxEntries = 50000
)

type archiveWriter struct {
	w    io.Writer
	left int
}

func (a *archiveWriter) Write(p []byte) (int, error) {
	if len(p) > a.left {
		return 0, invalid
	}
	a.left -= len(p)
	return a.w.Write(p)
}

func fileHeader(name string, size int64) *tar.Header {
	return &tar.Header{Name: name, Size: size, Mode: 0644, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
}

func validEntry(name string) bool {
	root, rel, ok := strings.Cut(name, "/")
	if !ok || (root != "src" && root != "base") || !fs.ValidPath(rel) || rel == "." ||
		len(name) > 1024 || strings.Count(name, "/") > 32 || strings.Contains(name, `\`) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	for part := range strings.SplitSeq(rel, "/") {
		if excluded(part) || len(part) > 255 {
			return false
		}
	}
	return true
}

func writeArchive(ctx context.Context, w io.Writer, prompt, src, base string) error {
	if len(prompt) == 0 || len(prompt) > maxPrompt {
		return invalid
	}
	tw := tar.NewWriter(&archiveWriter{w, maxArchive})
	if err := tw.WriteHeader(fileHeader("prompt", int64(len(prompt)))); err != nil {
		return err
	}
	if _, err := io.WriteString(tw, prompt); err != nil {
		return err
	}
	count := 0
	for prefix, dir := range map[string]string{"src": src, "base": base} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(dir, path)
			name := prefix + "/" + rel
			count++
			if err != nil || count > maxEntries || !validEntry(name) || !d.Type().IsRegular() {
				return invalid
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			fi, err := f.Stat()
			if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxFile {
				return invalid
			}
			if err = tw.WriteHeader(fileHeader(name, fi.Size())); err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			return err
		})
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

// Accept exactly the header encoding emitted above, including Go's path-only
// PAX extension for long or non-ASCII names. tar.Reader alone silently consumes
// extension headers and accepts missing end markers. Never extract metadata.
func nextHeader(r io.Reader) (*tar.Header, error) {
	var raw, canonical bytes.Buffer
	h, err := tar.NewReader(io.TeeReader(io.LimitReader(r, 4096), &raw)).Next()
	if err == io.EOF && raw.Len() == 1024 && bytes.Equal(raw.Bytes(), make([]byte, 1024)) {
		return nil, io.EOF
	}
	if err != nil || h.Typeflag != tar.TypeReg || h.Size < 0 || h.Size > maxFile ||
		tar.NewWriter(&canonical).WriteHeader(fileHeader(h.Name, h.Size)) != nil ||
		!bytes.Equal(raw.Bytes(), canonical.Bytes()) {
		return nil, invalid
	}
	return h, nil
}

func extractArchive(ctx context.Context, body io.Reader, dir string) (string, error) {
	r := &io.LimitedReader{R: body, N: maxArchive + 1}
	dirs := map[string]bool{}
	mkdir := func(name string) error {
		if dirs[name] {
			return nil
		}
		if len(dirs) >= maxEntries {
			return invalid
		}
		dirs[name] = true
		path := filepath.Join(dir, name)
		if err := os.Mkdir(path, 0755); err != nil {
			return err
		}
		return os.Chmod(path, 0755)
	}
	if mkdir("src") != nil || mkdir("base") != nil {
		return "", invalid
	}
	var prompt strings.Builder
	for i := 0; ; i++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		h, err := nextHeader(r)
		if err == io.EOF && i > 0 {
			var extra [1]byte
			if n, e := io.ReadFull(r, extra[:]); n == 0 && e == io.EOF && r.N > 0 {
				return prompt.String(), nil
			}
		}
		if err != nil || i > maxEntries || h.Size > r.N {
			return "", invalid
		}
		if i == 0 {
			if h.Name != "prompt" || h.Size == 0 || h.Size > maxPrompt {
				return "", invalid
			}
			_, err = io.CopyN(&prompt, r, h.Size)
		} else {
			if !validEntry(h.Name) {
				return "", invalid
			}
			// Private, freshly created tree. Only directories we created and
			// exclusive regular files can exist here.
			for j, c := range h.Name {
				if c == '/' && mkdir(h.Name[:j]) != nil {
					return "", invalid
				}
			}
			f, e := os.OpenFile(filepath.Join(dir, h.Name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
			if e != nil {
				return "", e
			}
			if err = f.Chmod(0644); err == nil {
				_, err = io.CopyN(f, r, h.Size)
			}
			if e = f.Close(); e != nil {
				return "", e
			}
		}
		var pad [512]byte
		if err != nil {
			return "", err
		}
		if _, err = io.ReadFull(r, pad[:(-h.Size)&511]); err != nil || pad != [512]byte{} {
			return "", invalid
		}
	}
}
