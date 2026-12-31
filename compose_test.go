package main

import (
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestCoolifyCompose(t *testing.T) {
	data, err := os.ReadFile("compose.coolify.yaml")
	must(t, err)
	var spec map[string]any
	must(t, yaml.Unmarshal(data, &spec))
	keys := func(m map[string]any) string { return strings.Join(slices.Sorted(maps.Keys(m)), " ") }
	check := func(got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	check(keys(spec), "configs networks secrets services volumes")
	check(keys(spec["volumes"].(map[string]any)), "control jobs")
	services := spec["services"].(map[string]any)
	check(keys(services), "agent app broker")
	app := services["app"].(map[string]any)
	broker := services["broker"].(map[string]any)
	agent := services["agent"].(map[string]any)
	// Keep service options closed: no env_file, hostname overrides, host
	// ports, privilege escalation, inherited mounts or alternate networks.
	check(keys(app), "build cap_drop command configs depends_on environment expose healthcheck labels networks restart secrets security_opt stop_grace_period user volumes")
	check(app["stop_grace_period"], "90s")
	check(broker["stop_grace_period"], "105s")
	check(keys(broker), "build command configs depends_on environment healthcheck restart stop_grace_period user volumes")
	check(keys(agent), "build cap_drop entrypoint image network_mode pull_policy read_only restart security_opt")
	check(app["user"], "10001:10001")
	check(app["expose"], []any{"8080"})
	check(app["networks"], []any{"proxy"})
	check(spec["networks"], map[string]any{"proxy": map[string]any{"external": true, "name": "${DOOV_INSTANCE:?set a unique instance slug}"}})
	check(app["volumes"], []any{"control:/control:ro"})
	check(broker["user"], "0:0")
	check(broker["volumes"], []any{map[string]any{
		"type": "bind", "source": "/var/run/docker.sock", "target": "/var/run/docker.sock",
		"bind": map[string]any{"create_host_path": false},
	}, "control:/control", "jobs:/jobs"})
	check(keys(app["environment"].(map[string]any)), "DASHBOARD_ACCESS_KEY DATABASE_URL GITHUB_APP_ID GITHUB_PRIVATE_KEY_FILE MCP_ACCESS_KEY WEBHOOK_SECRET")
	env := broker["environment"].(map[string]any)
	check(keys(env), "DOOV_RUNNER_IMAGE OPENAI_API_KEY OPENCODE_API_KEY")
	check(env["DOOV_RUNNER_IMAGE"], agent["image"])
	check(agent["image"], "doov-agent-${DOOV_INSTANCE:?set a unique instance slug}:unified")
	check(agent["network_mode"], "none")
	check(agent["entrypoint"], []any{"/bin/true"})
	check(agent["restart"], "no")
	check(agent["pull_policy"], "never")
	check(agent["build"].(map[string]any)["dockerfile"], "Dockerfile.agent")
	check(keys(agent["build"].(map[string]any)), "context dockerfile labels")
	for name, service := range map[string]map[string]any{"app": app, "broker": broker} {
		check(service["build"], map[string]any{"context": ".", "target": name})
		check(service["configs"], []any{map[string]any{"source": "policy", "target": "/run/doov.yaml"}})
	}
	check(spec["configs"], map[string]any{"policy": map[string]any{"environment": "DOOV_CONFIG_YAML"}})
	check(spec["secrets"], map[string]any{"github": map[string]any{"environment": "GITHUB_PRIVATE_KEY_PEM"}})
	check(app["healthcheck"].(map[string]any)["test"], []any{"CMD", "doov", "-http-health"})
	check(broker["healthcheck"].(map[string]any)["test"], []any{"CMD", "doov", "-runner-health", "-config", "/run/doov.yaml"})
	check(app["depends_on"], map[string]any{"broker": map[string]any{"condition": "service_healthy"}})
	check(broker["depends_on"], map[string]any{"agent": map[string]any{"condition": "service_completed_successfully"}})
}
