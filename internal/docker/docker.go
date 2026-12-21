package docker

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type Container struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Image  string `json:"image"`
	Status string `json:"status"`
	State  string `json:"state"`
}

type CreateRequest struct {
	ContainerID   int               `json:"container_id"`
	Name          string            `json:"name"`
	Image         string            `json:"image"`
	ProjectPath   string            `json:"project_path"`
	Environment   map[string]string `json:"environment"`
	Ports         []string          `json:"ports"`
	Volumes       []string          `json:"volumes"`
	RestartPolicy string            `json:"restart_policy"`
	UseProxy      bool              `json:"use_proxy"`
	ProxyURL      string            `json:"proxy_url"`
	ComposeYAML   string            `json:"compose_yaml"`
}

var safeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func projectDirectory(baseDir, projectPath string) (string, error) {
	if !safeName.MatchString(projectPath) {
		return "", fmt.Errorf("invalid project path")
	}

	base, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, projectPath)
	resolved, err := filepath.Abs(dir)
	if err != nil || filepath.Dir(resolved) != base {
		return "", fmt.Errorf("project path escapes docker project directory")
	}
	return resolved, nil
}

func CreateContainer(baseDir string, req CreateRequest) (Container, error) {
	if !safeName.MatchString(req.Name) || req.Image == "" {
		return Container{}, fmt.Errorf("invalid container name or image")
	}
	dir, err := projectDirectory(baseDir, req.ProjectPath)
	if err != nil {
		return Container{}, err
	}
	if err := os.MkdirAll(dir, 0750); err != nil {
		return Container{}, fmt.Errorf("create project directory: %w", err)
	}

	if strings.TrimSpace(req.ComposeYAML) != "" {
		if err := writeComposeProject(dir, req.ComposeYAML, req.Environment, req.UseProxy, req.ProxyURL); err != nil {
			return Container{}, err
		}
		if err := runCompose(dir, "up", "-d"); err != nil {
			return Container{}, err
		}
		return inspectProjectContainer(dir, req.Name)
	}

	environment := req.Environment
	if environment == nil {
		environment = map[string]string{}
	}
	service := map[string]any{
		"image": req.Image, "container_name": req.Name,
		"restart": req.RestartPolicy, "environment": environment,
	}
	if req.UseProxy && req.ProxyURL != "" {
		environment["HTTP_PROXY"] = req.ProxyURL
		environment["HTTPS_PROXY"] = req.ProxyURL
	}
	if len(req.Ports) > 0 {
		service["ports"] = req.Ports
	}
	if len(req.Volumes) > 0 {
		service["volumes"] = req.Volumes
	}
	compose := map[string]any{"services": map[string]any{req.Name: service}}
	data, err := yaml.Marshal(compose)
	if err != nil {
		return Container{}, fmt.Errorf("encode compose file: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), data, 0600); err != nil {
		return Container{}, fmt.Errorf("write compose file: %w", err)
	}

	if err := runCompose(dir, "up", "-d"); err != nil {
		return Container{}, err
	}
	return inspectContainer(req.Name)
}

// writeComposeProject stores a Compose file supplied by the dashboard. The
// environment editor is written to the standard .env file so ${VARIABLE}
// references in the pasted Compose YAML work as expected.
func writeComposeProject(dir, composeYAML string, environment map[string]string, useProxy bool, proxyURL string) error {
	var document map[string]any
	if err := yaml.Unmarshal([]byte(composeYAML), &document); err != nil {
		return fmt.Errorf("invalid docker compose YAML: %w", err)
	}
	services, ok := document["services"].(map[string]any)
	if !ok || len(services) == 0 {
		return fmt.Errorf("invalid docker compose YAML: services must be a non-empty map")
	}
	if useProxy && strings.TrimSpace(proxyURL) != "" {
		for _, rawService := range services {
			service, ok := rawService.(map[string]any)
			if !ok {
				continue
			}
			envValues := map[string]any{}
			switch current := service["environment"].(type) {
			case map[string]any:
				for key, value := range current {
					envValues[key] = value
				}
			case []any:
				for _, item := range current {
					if value, ok := item.(string); ok {
						parts := strings.SplitN(value, "=", 2)
						if len(parts) == 2 {
							envValues[parts[0]] = parts[1]
						}
					}
				}
			}
			envValues["HTTP_PROXY"] = proxyURL
			envValues["HTTPS_PROXY"] = proxyURL
			envValues["ALL_PROXY"] = proxyURL
			service["environment"] = envValues
		}
	}
	composeData, err := yaml.Marshal(document)
	if err != nil {
		return fmt.Errorf("encode docker compose YAML: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), composeData, 0600); err != nil {
		return fmt.Errorf("write docker-compose.yml: %w", err)
	}
	if len(environment) > 0 {
		var lines []string
		for key, value := range environment {
			lines = append(lines, key+"="+value)
		}
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
			return fmt.Errorf("write compose environment: %w", err)
		}
	}
	return nil
}

func inspectProjectContainer(dir, preferredName string) (Container, error) {
	if preferredName != "" {
		if container, err := inspectContainer(preferredName); err == nil {
			return container, nil
		}
	}
	output, err := composeCommand(dir, "ps", "-q").Output()
	if err != nil {
		return Container{}, fmt.Errorf("docker compose ps: %w", err)
	}
	ids := strings.Fields(string(output))
	if len(ids) == 0 {
		return Container{}, fmt.Errorf("docker compose started no containers")
	}
	return inspectContainer(ids[0])
}

func StartContainer(baseDir, projectPath string) error {
	dir, err := projectDirectory(baseDir, projectPath)
	if err != nil {
		return err
	}
	return runCompose(dir, "start")
}

func StopContainer(baseDir, projectPath string) error {
	dir, err := projectDirectory(baseDir, projectPath)
	if err != nil {
		return err
	}
	return runCompose(dir, "stop")
}

func RestartContainer(baseDir, projectPath string) error {
	dir, err := projectDirectory(baseDir, projectPath)
	if err != nil {
		return err
	}
	return runCompose(dir, "restart")
}

func RemoveContainer(baseDir, projectPath string) error {
	dir, err := projectDirectory(baseDir, projectPath)
	if err != nil {
		return err
	}
	if err := runCompose(dir, "down", "--remove-orphans"); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

func composeCommand(dir string, args ...string) *exec.Cmd {
	return exec.Command("docker", append([]string{"compose", "-f", filepath.Join(dir, "docker-compose.yml")}, args...)...)
}

func runCompose(dir string, args ...string) error {
	output, err := composeCommand(dir, args...).CombinedOutput()
	if err != nil {
		message := strings.TrimSpace(string(output))
		if message == "" {
			return fmt.Errorf("docker compose %s: %w", strings.Join(args, " "), err)
		}
		return fmt.Errorf("docker compose %s: %s", strings.Join(args, " "), message)
	}
	return nil
}

func inspectContainer(name string) (Container, error) {
	output, err := exec.Command("docker", "inspect", "--format", "{{json .}}", name).Output()
	if err != nil {
		return Container{}, fmt.Errorf("docker inspect: %w", err)
	}
	var raw struct {
		ID     string `json:"Id"`
		Name   string `json:"Name"`
		Config struct {
			Image string `json:"Image"`
		} `json:"Config"`
		State struct {
			Status  string `json:"Status"`
			Running bool   `json:"Running"`
		} `json:"State"`
	}
	if err := json.Unmarshal(output, &raw); err != nil {
		return Container{}, err
	}
	return Container{ID: raw.ID, Name: strings.TrimPrefix(raw.Name, "/"), Image: raw.Config.Image, Status: raw.State.Status, State: raw.State.Status}, nil
}

func RegistryLogin(registry, username, token string) error {
	cmd := exec.Command("docker", "login", registry, "--username", username, "--password-stdin")
	cmd.Stdin = strings.NewReader(token)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker login failed: %s", strings.TrimSpace(string(output)))
	}
	return nil
}

func PullImage(image string) error {
	cmd := exec.Command("docker", "pull", image)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker pull failed: %s", strings.TrimSpace(string(output)))
	}
	return nil
}

func GetContainers(projectDir string) ([]Container, error) {
	cmd := exec.Command(
		"docker",
		"ps",
		"-a",
		"--format",
		"{{json .}}",
	)

	cmd.Dir = projectDir

	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf(
			"docker ps failed: %w",
			err,
		)
	}

	var containers []Container

	scanner := bufio.NewScanner(
		bytes.NewReader(output),
	)

	for scanner.Scan() {
		line := scanner.Bytes()

		if len(line) == 0 {
			continue
		}

		var raw struct {
			ID     string `json:"ID"`
			Names  string `json:"Names"`
			Image  string `json:"Image"`
			Status string `json:"Status"`
			State  string `json:"State"`
		}

		if err := json.Unmarshal(line, &raw); err != nil {
			return nil, fmt.Errorf(
				"parse docker output: %w",
				err,
			)
		}

		containers = append(
			containers,
			Container{
				ID:     raw.ID,
				Name:   raw.Names,
				Image:  raw.Image,
				Status: raw.Status,
				State:  raw.State,
			},
		)
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return containers, nil
}
