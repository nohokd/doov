package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

const (
	openModel = "openai/gpt-6.3-astra#low"
	goModel   = "opencode-go/deepseek-v4.1-flash"
	both      = "providers: {openai: {network: doov-model-openai}, opencode-go: {network: doov-model-go}}"
	legacy    = "network: doov-model-private, key_file: /etc/doov/model/openai.key"
)

var invalidModels = []string{
	"", "openai/gpt", "openai/#low", "openai/gpt#", "opencode-go/", "opencode-go/x#",
	"opencode-go/x#med#hi", "opencode-go/x/y", "opencode-go/-x", "opencode-go/..",
	"opencode-go/x --model", "openai/gpt#low\n", "deepseek/deepseek-v4-pro", "opencode/x", "other/x#low",
}

func modelConfig(review, coding, fields string, live bool) (Config, error) {
	if fields != "" {
		fields = "image: doov@sha256:" + strings.Repeat("f", 64) + ", " + fields
	}
	return config(fmt.Appendf(nil, `review_model: %q
coding_model: %q
sandbox: {%s}
repos: {org/r: {installation: 1, target: main, live: %t}}`, review, coding, fields, live))
}

func TestProviderConfig(t *testing.T) {
	c, err := config([]byte("repos: {org/r: {installation: 1, target: main}}"))
	must(t, err)
	if c.Review != openModel || c.Coding != "openai/gpt-6.3-astra#medium" {
		t.Fatal("OpenAI defaults changed")
	}
	for _, field := range []string{"review_model", "coding_model"} {
		if _, err := config([]byte(field + ": null\nrepos: {org/r: {installation: 1, target: main}}")); err == nil {
			t.Fatal("explicit null selected a default model")
		}
	}
	_, err = modelConfig(goModel, openModel, "", false)
	must(t, err)
	for _, tc := range []struct {
		model, fields, network, env, file string
	}{
		{openModel, "providers: {openai: {network: doov-model-a}}", "doov-model-a", "OPENAI_API_KEY", ""},
		{goModel, "providers: {opencode-go: {network: doov-model-b}}", "doov-model-b", "OPENCODE_API_KEY", ""},
		{"opencode-go/deepseek-v4-pro#high", both, "doov-model-go", "OPENCODE_API_KEY", ""},
		{"opencode-go/another-model", both, "doov-model-go", "OPENCODE_API_KEY", ""},
		{openModel, legacy, "doov-model-private", "", "/etc/doov/model/openai.key"},
	} {
		c, err := modelConfig(tc.model, tc.model, tc.fields, true)
		must(t, err)
		r, err := c.Sandbox.route(tc.model)
		must(t, err)
		if r != (modelRoute{tc.network, tc.env, tc.file}) {
			t.Fatalf("incorrect route for %s", tc.model)
		}
	}
	for _, m := range invalidModels {
		if _, err := modelConfig(m, openModel, "", false); err == nil {
			t.Fatalf("invalid advisory model %q accepted", m)
		}
		if _, err := modelConfig(openModel, m, both, true); err == nil {
			t.Fatalf("invalid coding model %q accepted", m)
		}
	}
	for _, fields := range []string{
		"", legacy, "providers: {}", "providers: {openai: {network: doov-model-a}}",
		"providers: {opencode-go: {network: doov-model-b}}",
	} {
		if _, err := modelConfig(goModel, openModel, fields, true); err == nil {
			t.Fatal("accepted incomplete mixed setup")
		}
	}
	for _, fields := range []string{
		"network: doov-model-a", "key_file: /etc/doov/model/openai.key",
		"network: doov-model-a, key_file: /etc/doov/model/../secret.key",
		both + ", " + legacy, both + ", key_file: /etc/doov/model/openai.key",
		both + ", network: doov-model-a", both + ", api_key: fixture",
		strings.Replace(both, "doov-model-go", "doov-model-openai", 1),
		strings.Replace(both, "opencode-go:", "deepseek:", 1),
		strings.Replace(both, "opencode-go:", "openai:", 1),
		"providers: {openai: {network: doov-model-a, key_file: /etc/doov/model/openai.key}}",
		"providers: {openai: {network: doov-model-a, key_env: DEEPSEEK_API_KEY}}",
		"providers: {openai: fixture}", "providers: {openai: null}",
	} {
		if _, err := modelConfig(openModel, openModel, fields, false); err == nil || strings.Contains(err.Error(), "fixture") {
			t.Fatal("unsafe sandbox config accepted or disclosed")
		}
	}
	for _, name := range []string{"", "host", "bridge", "default", "container:app", "doov-model-", "doov-model-A", "doov-model-a,b", "doov-model-a/.."} {
		if _, err := modelConfig(openModel, goModel, strings.Replace(both, "doov-model-go", name, 1), true); err == nil {
			t.Fatalf("accepted network %q", name)
		}
	}
	c, err = modelConfig(openModel, goModel, both, true)
	must(t, err)
	for _, image := range []string{"", "doov:latest", "doov@sha256:abc"} {
		c.Sandbox.Image = image
		if _, err := c.Sandbox.route(openModel); err == nil {
			t.Fatal("accepted unpinned image")
		}
	}
}

func TestModelKeys(t *testing.T) {
	t.Setenv("DEEPSEEK_API_KEY", "fixture-direct")
	c, err := modelConfig(openModel, goModel, both, true)
	must(t, err)
	t.Setenv("OPENAI_API_KEY", "fixture-a")
	t.Setenv("OPENCODE_API_KEY", "fixture-b")
	if err := c.checkModelKeys(); err == nil || strings.Contains(err.Error(), "fixture") {
		t.Fatal("direct credential accepted or disclosed")
	}
	must(t, os.Unsetenv("DEEPSEEK_API_KEY"))
	must(t, c.checkModelKeys())
	for _, model := range []string{openModel, goModel} {
		r, err := c.Sandbox.route(model)
		must(t, err)
		for _, value := range []string{"", " fixture", "fixture ", "fixture\n", "fixture\r", "fixture\tkey", "fixture\nkey", "fixture\x01", "fixture\x7f", "fixture\u00a0", strings.Repeat("x", maxKeyBytes+1)} {
			t.Setenv(r.keyEnv, value)
			if key, err := r.key(); key != "" || !errors.Is(err, badKey) || !errors.Is(c.checkModelKeys(), badKey) {
				t.Fatal("invalid key accepted or disclosed")
			}
		}
		must(t, os.Unsetenv(r.keyEnv))
		if _, err := r.key(); !errors.Is(err, badKey) {
			t.Fatal("missing key fell back")
		}
		t.Setenv(r.keyEnv, "fixture")
	}
	t.Setenv("OPENAI_API_KEY", "")
	c.Review = goModel
	must(t, c.checkModelKeys()) // Unselected provider needs no credential.
}

func TestLegacyKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	dir := t.TempDir()
	r := modelRoute{keyFile: dir + "/legacy.key"}
	for _, v := range []string{"fixture", "fixture\n", "", "\n", "fixture\n\n", "fixture\r\n", "fixture\nkey", "fixture\x00", "fixture key"} {
		must(t, os.WriteFile(r.keyFile, []byte(v), 0600))
		key, err := r.key()
		if v == "fixture" || v == "fixture\n" {
			if err != nil || key != "fixture" {
				t.Fatal("valid legacy key rejected")
			}
		} else if !errors.Is(err, badKey) || key != "" {
			t.Fatal("bad legacy file accepted")
		}
	}
	must(t, os.WriteFile(r.keyFile, []byte("fixture"), 0600))
	t.Setenv("OPENAI_API_KEY", "fixture-env")
	if _, err := r.key(); !errors.Is(err, badKey) {
		t.Fatal("ambiguous credential accepted")
	}
	t.Setenv("OPENAI_API_KEY", "")
	must(t, os.Symlink(r.keyFile, dir+"/link"))
	if _, err := readLegacyKey(dir + "/link"); !errors.Is(err, badKey) {
		t.Fatal("followed key symlink")
	}
	must(t, os.Chmod(r.keyFile, 0640))
	for _, path := range []string{dir, dir + "/missing", r.keyFile} {
		if _, err := readLegacyKey(path); !errors.Is(err, badKey) {
			t.Fatal("accepted non-private, non-regular or missing file")
		}
	}
}
