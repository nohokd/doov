package main

import (
	"archive/tar"
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestRunnerArchive(t *testing.T) {
	src, base, stage := t.TempDir(), t.TempDir(), t.TempDir()
	name := "nested/é" + strings.Repeat("x", 150)
	must(t, os.Mkdir(src+"/nested", 0700))
	must(t, os.WriteFile(src+"/"+name, []byte("change"), 0600))
	must(t, os.WriteFile(base+"/empty", nil, 0600))
	var buf bytes.Buffer
	must(t, writeArchive(t.Context(), &buf, "task\n", src, base))
	data := buf.Bytes()
	p, err := extractArchive(t.Context(), bytes.NewReader(data), stage)
	must(t, err)
	if p != "task\n" {
		t.Fatal("prompt changed")
	}
	for path, want := range map[string]string{"src/" + name: "change", "base/empty": ""} {
		got, err := os.ReadFile(stage + "/" + path)
		must(t, err)
		if string(got) != want {
			t.Fatal(path)
		}
	}
	reject := func(raw []byte) {
		t.Helper()
		if _, err := extractArchive(t.Context(), bytes.NewReader(raw), t.TempDir()); err == nil {
			t.Fatal("accepted malformed archive")
		}
	}
	reject(nil)
	reject(data[:len(data)-1])
	reject(data[:len(data)-1024])
	reject(append(bytes.Clone(data), 0))
	data[519] = 1
	reject(data)
	must(t, os.Symlink("empty", base+"/sym"))
	if writeArchive(t.Context(), &buf, "task", src, base) == nil {
		t.Fatal("sent symlink")
	}
}

func TestRunnerInvalidEntries(t *testing.T) {
	prompt := fileHeader("prompt", 1)
	makeTar := func(headers ...*tar.Header) []byte {
		t.Helper()
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for _, h := range headers {
			must(t, tw.WriteHeader(h))
			if h.Size > 1 {
				return b.Bytes()
			}
			if h.Size == 1 {
				_, err := tw.Write([]byte("x"))
				must(t, err)
			}
		}
		must(t, tw.Close())
		return b.Bytes()
	}
	reject := func(headers ...*tar.Header) {
		t.Helper()
		if _, e := extractArchive(t.Context(), bytes.NewReader(makeTar(headers...)), t.TempDir()); e == nil {
			t.Fatalf("accepted %v", headers)
		}
	}
	for _, name := range []string{"src", "prompt", "/src/a", "other/a", "base/../a", "src/./x", "src//a", "base/x\\y", "src/.Git/a", "base/sub/AGENTS.md", "src/a\nb", "src/" + strings.Repeat("a/", 33) + "b"} {
		reject(prompt, fileHeader(name, 0))
	}
	for _, kind := range []byte{tar.TypeSymlink, tar.TypeLink, tar.TypeDir, tar.TypeFifo, tar.TypeChar} {
		h := fileHeader("src/a", 0)
		h.Typeflag = kind
		if kind == tar.TypeSymlink || kind == tar.TypeLink {
			h.Linkname = "base/file"
		}
		reject(prompt, h)
	}
	h := fileHeader("base/file", 0)
	reject(h)
	reject(prompt, h, h)
	reject(prompt, h, fileHeader("base/file/sub", 0))
	reject(fileHeader("prompt", maxPrompt+1))
	reject(prompt, fileHeader("src/huge", maxFile+1))
	h.PAXRecords = map[string]string{"custom": "extra"}
	reject(prompt, h)
}
