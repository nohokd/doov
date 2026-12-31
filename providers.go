package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"syscall"
)

type Sandbox struct {
	RunnerSocket string `yaml:"runner_socket"`
	Image        string
	Providers    map[string]*Provider
	// Legacy OpenAI-only configuration.
	Network string
	KeyFile string `yaml:"key_file"`
}

type Provider struct {
	Network string
}

type modelRoute struct {
	network, keyEnv, keyFile string
}

var (
	providerKeys = map[string]string{"openai": "OPENAI_API_KEY", "opencode-go": "OPENCODE_API_KEY"}
	modelPart    = regexp.MustCompile(`^[a-zA-Z0-9][\w.-]*$`)
	networkName  = regexp.MustCompile(`^doov-model-[a-z0-9][a-z0-9_-]*$`)
	keyPath      = regexp.MustCompile(`^/etc/doov/model/[a-zA-Z0-9_-]+\.key$`)
	socketPath   = regexp.MustCompile(`^(/[a-zA-Z0-9_-]+)+/[a-zA-Z0-9_-]+\.sock$`)
	badSandbox   = errors.New("invalid sandbox image, provider networks or legacy key configuration")
	badKey       = errors.New("missing, invalid or ambiguous model credential")
)

// An empty route is valid only for an entirely disabled advisory sandbox.
// The model prefix fixes both the credential source and the egress network.
func (s Sandbox) route(model string) (modelRoute, error) {
	provider, id, _ := strings.Cut(model, "/")
	name, variant, hasVariant := strings.Cut(id, "#")
	env := providerKeys[provider]
	if env == "" || provider == "openai" && !hasVariant ||
		!modelPart.MatchString(name) || hasVariant && !modelPart.MatchString(variant) {
		return modelRoute{}, errors.New("expected openai/<model>#variant or opencode-go/<model>[#variant]")
	}
	if s.RunnerSocket != "" {
		if !socketPath.MatchString(s.RunnerSocket) || len(s.RunnerSocket) > 100 || len(model) > 256 ||
			s.Image != "" || s.Network != "" || s.KeyFile != "" || s.Providers != nil {
			return modelRoute{}, badSandbox
		}
		return modelRoute{keyEnv: env}, nil
	}
	if s.Image == "" && s.Network == "" && s.KeyFile == "" && s.Providers == nil {
		return modelRoute{}, nil
	}
	if !digest.MatchString(s.Image) {
		return modelRoute{}, badSandbox
	}
	if s.Providers == nil {
		if provider != "openai" || !networkName.MatchString(s.Network) || !keyPath.MatchString(s.KeyFile) {
			return modelRoute{}, badSandbox
		}
		return modelRoute{network: s.Network, keyFile: s.KeyFile}, nil
	}
	if s.Network != "" || s.KeyFile != "" || s.Providers[provider] == nil {
		return modelRoute{}, badSandbox
	}
	seen := make(map[string]bool)
	for name, p := range s.Providers {
		if providerKeys[name] == "" || p == nil || !networkName.MatchString(p.Network) || seen[p.Network] {
			return modelRoute{}, badSandbox
		}
		seen[p.Network] = true
	}
	return modelRoute{network: s.Providers[provider].Network, keyEnv: env}, nil
}

func (s Sandbox) enabled() bool { return s.Image != "" || s.RunnerSocket != "" }

func (c Config) checkModelKeys() error {
	if c.Sandbox.RunnerSocket != "" {
		for _, name := range []string{"OPENAI_API_KEY", "OPENCODE_API_KEY", "DEEPSEEK_API_KEY", "DOCKER_HOST", "DOCKER_CONTEXT"} {
			if _, set := os.LookupEnv(name); set {
				return errors.New("runner client must have no provider credentials or Docker access")
			}
		}
		if _, err := os.Stat("/var/run/docker.sock"); !os.IsNotExist(err) || os.Geteuid() == 0 {
			return errors.New("runner client requires non-root service without Docker socket")
		}
		return nil
	}
	return c.checkLocalKeys()
}

func (c Config) checkLocalKeys() error {
	if _, set := os.LookupEnv("DEEPSEEK_API_KEY"); set {
		return errors.New("direct DeepSeek credentials are unsupported; use OpenCode Go")
	}
	if !c.Sandbox.enabled() {
		return nil
	}
	for _, model := range []string{c.Review, c.Coding} {
		r, err := c.Sandbox.route(model)
		if err != nil {
			return err
		}
		if _, err = r.key(); err != nil {
			if r.keyFile != "" {
				return fmt.Errorf("sandbox.key_file: %w", err)
			}
			return fmt.Errorf("%s: %w", r.keyEnv, err)
		}
	}
	return nil
}

const maxKeyBytes = 16 << 10

func (r modelRoute) key() (string, error) {
	var key string
	switch {
	case r.keyFile != "":
		if os.Getenv("OPENAI_API_KEY") != "" {
			return "", badKey
		}
		var err error
		key, err = readLegacyKey(r.keyFile)
		if err != nil {
			return "", err
		}
	case r.keyEnv != "":
		key = os.Getenv(r.keyEnv)
	default:
		return "", errors.New("sandbox unavailable")
	}
	if len(key) == 0 || len(key) > maxKeyBytes {
		return "", badKey
	}
	for i := range len(key) {
		if key[i] < '!' || key[i] > '~' {
			return "", badKey
		}
	}
	return key, nil
}

func readLegacyKey(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", badKey
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", badKey
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeyBytes+2))
	if err != nil {
		return "", badKey
	}
	return strings.TrimSuffix(string(data), "\n"), nil
}
