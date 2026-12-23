package hubsetup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// ServiceStatus is one container as `docker compose ps` reports it.
type ServiceStatus struct {
	Service string
	State   string
	Health  string
}

// ContainerInfo is one container in a Compose project, with its name and
// labels. Name is without Docker's leading slash.
type ContainerInfo struct {
	Name   string
	Labels map[string]string
}

// Docker is the small part of the Docker CLI the hub setup commands use. It is
// an interface so tests can run without Docker; DockerCLI is the real
// implementation.
type Docker interface {
	// ImageExists reports whether an image is present locally.
	ImageExists(ctx context.Context, image string) (bool, error)
	// ImageID returns the ID of the image behind a tag. An empty string means
	// the image is absent.
	ImageID(ctx context.Context, image string) (string, error)
	// ContainerImageID returns the image ID used by a service's running
	// container. An empty string means no running container was found.
	ContainerImageID(ctx context.Context, hubFolder, service string) (string, error)
	// Build builds the hub image from a source checkout.
	Build(ctx context.Context, repoDir, dockerfile, image string) error
	// Up runs `docker compose up -d` in the hub folder, optionally for only the
	// named services.
	Up(ctx context.Context, hubFolder string, services ...string) error
	// Status lists the containers in the hub folder.
	Status(ctx context.Context, hubFolder string) ([]ServiceStatus, error)
	// VolumeLabels returns the labels on a named volume. found is false when
	// the volume does not exist.
	VolumeLabels(ctx context.Context, name string) (labels map[string]string, found bool, err error)
	// ProjectContainers lists every container, running or not, in a Compose
	// project. The project name is the `name:` value in compose.yaml.
	ProjectContainers(ctx context.Context, project string) ([]ContainerInfo, error)
	// Exec runs a command in a running service and returns its stdout.
	Exec(ctx context.Context, hubFolder, service string, args ...string) ([]byte, error)
	// ExecInput runs a command in a running service with stdin and returns its
	// stdout. Secrets are passed only this way, never in arguments or the
	// environment.
	ExecInput(ctx context.Context, hubFolder, service string, stdin []byte, args ...string) ([]byte, error)
}

// DockerCLI runs the docker command-line tool. Log receives build and compose
// progress; it never receives command output that may contain a secret, because
// Exec keeps stdout to itself and only includes stderr in its error (secrets
// reach a container only on stdin).
type DockerCLI struct {
	// Log receives build and compose progress. Nil discards it.
	Log io.Writer
}

// ImageExists reports whether docker has the image locally.
func (d DockerCLI) ImageExists(ctx context.Context, image string) (bool, error) {
	cmd := exec.CommandContext(ctx, "docker", "image", "inspect", image) //nolint:gosec // fixed subcommand and an operator-chosen image name.
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("hubsetup: docker image inspect %s: %w", image, err)
}

// ImageID returns the ID of the image behind a tag. An empty string means the
// image is absent.
func (d DockerCLI) ImageID(ctx context.Context, image string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", image) //nolint:gosec // fixed subcommand and an operator-chosen image name.
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", nil
		}
		return "", fmt.Errorf("hubsetup: docker image inspect %s: %w", image, err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// ContainerImageID returns the image ID used by a service's running container.
// An empty string means no running container was found.
func (d DockerCLI) ContainerImageID(ctx context.Context, hubFolder, service string) (string, error) {
	ps := exec.CommandContext(ctx, "docker", "compose", "ps", "-q", service) //nolint:gosec // fixed subcommand and an operator-chosen service name.
	ps.Dir = hubFolder
	var listed bytes.Buffer
	ps.Stdout = &listed
	ps.Stderr = io.Discard
	if err := ps.Run(); err != nil {
		return "", fmt.Errorf("hubsetup: docker compose ps %s: %w", service, err)
	}
	ids := strings.Fields(listed.String())
	if len(ids) == 0 {
		return "", nil
	}

	inspect := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.Image}}", ids[0]) //nolint:gosec // container ID listed by Docker.
	var stdout bytes.Buffer
	inspect.Stdout = &stdout
	inspect.Stderr = io.Discard
	if err := inspect.Run(); err != nil {
		return "", fmt.Errorf("hubsetup: docker inspect %s: %w", ids[0], err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Build builds the hub image. The Dockerfile path is relative to repoDir.
func (d DockerCLI) Build(ctx context.Context, repoDir, dockerfile, image string) error {
	cmd := exec.CommandContext(ctx, "docker", "build", "-f", dockerfile, "-t", image, ".") //nolint:gosec // fixed subcommand and operator-chosen paths.
	cmd.Dir = repoDir
	cmd.Stdout = d.logWriter()
	cmd.Stderr = d.logWriter()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("hubsetup: docker build %s: %w", image, err)
	}
	return nil
}

// Up starts or recreates the hub's containers.
func (d DockerCLI) Up(ctx context.Context, hubFolder string, services ...string) error {
	args := append([]string{"compose", "up", "-d"}, services...)
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // fixed subcommand and operator-chosen service names.
	cmd.Dir = hubFolder
	cmd.Stdout = d.logWriter()
	cmd.Stderr = d.logWriter()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("hubsetup: docker compose up: %w", err)
	}
	return nil
}

// Status lists the hub's containers.
func (d DockerCLI) Status(ctx context.Context, hubFolder string) ([]ServiceStatus, error) {
	cmd := exec.CommandContext(ctx, "docker", "compose", "ps", "--format", "json") //nolint:gosec // fixed subcommand.
	cmd.Dir = hubFolder
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("hubsetup: docker compose ps: %w", err)
	}
	return parseComposePS(stdout.Bytes())
}

// VolumeLabels returns the labels on a named volume. It lists volume names
// first so a missing volume is reported without parsing Docker's error text.
func (d DockerCLI) VolumeLabels(ctx context.Context, name string) (map[string]string, bool, error) {
	list := exec.CommandContext(ctx, "docker", "volume", "ls", "--format", "{{.Name}}") //nolint:gosec // fixed subcommand.
	var listed bytes.Buffer
	list.Stdout = &listed
	list.Stderr = io.Discard
	if err := list.Run(); err != nil {
		return nil, false, fmt.Errorf("hubsetup: docker volume ls: %w", err)
	}

	found := false
	for _, line := range strings.Split(listed.String(), "\n") {
		if strings.TrimSpace(line) == name {
			found = true
			break
		}
	}
	if !found {
		return nil, false, nil
	}

	inspect := exec.CommandContext(ctx, "docker", "volume", "inspect", name, "--format", "{{json .Labels}}") //nolint:gosec // operator-named volume.
	var stdout bytes.Buffer
	inspect.Stdout = &stdout
	inspect.Stderr = io.Discard
	if err := inspect.Run(); err != nil {
		return nil, false, fmt.Errorf("hubsetup: docker volume inspect %s: %w", name, err)
	}
	trimmed := bytes.TrimSpace(stdout.Bytes())
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]string{}, true, nil
	}
	var labels map[string]string
	if err := json.Unmarshal(trimmed, &labels); err != nil {
		return nil, false, fmt.Errorf("hubsetup: decode labels for volume %s: %w", name, err)
	}
	return labels, true, nil
}

// ProjectContainers lists every container in a Compose project, running or
// not, with its labels. It selects by Compose's own project label, so it finds
// resources made by any install that uses the fixed project name.
func (d DockerCLI) ProjectContainers(ctx context.Context, project string) ([]ContainerInfo, error) {
	list := exec.CommandContext(ctx, "docker", "ps", "-a", "-q", "--filter", "label=com.docker.compose.project="+project) //nolint:gosec // fixed subcommand and operator-chosen project name.
	var listed bytes.Buffer
	list.Stdout = &listed
	list.Stderr = io.Discard
	if err := list.Run(); err != nil {
		return nil, fmt.Errorf("hubsetup: docker ps for project %s: %w", project, err)
	}
	ids := strings.Fields(listed.String())
	if len(ids) == 0 {
		return nil, nil
	}

	inspect := exec.CommandContext(ctx, "docker", append([]string{"inspect"}, ids...)...) //nolint:gosec // container IDs listed by Docker.
	var stdout bytes.Buffer
	inspect.Stdout = &stdout
	inspect.Stderr = io.Discard
	if err := inspect.Run(); err != nil {
		return nil, fmt.Errorf("hubsetup: docker inspect containers for project %s: %w", project, err)
	}

	var raw []struct {
		Name   string `json:"Name"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
		return nil, fmt.Errorf("hubsetup: decode docker inspect output: %w", err)
	}

	containers := make([]ContainerInfo, 0, len(raw))
	for _, container := range raw {
		containers = append(containers, ContainerInfo{
			Name:   strings.TrimPrefix(container.Name, "/"),
			Labels: container.Config.Labels,
		})
	}
	return containers, nil
}

// ExecError reports a failed command inside a container. Stderr explains the
// failure and is safe to show: secrets reach the container only on stdin, never
// in arguments or the environment, and stdin is never stored here. Err is the
// underlying command error.
type ExecError struct {
	Service string
	Err     error
	Stderr  string
}

// Error includes the service, the command error and its stderr.
func (e *ExecError) Error() string {
	msg := fmt.Sprintf("hubsetup: docker compose exec %s: %v", e.Service, e.Err)
	if stderr := strings.TrimSpace(e.Stderr); stderr != "" {
		msg += "\n" + stderr
	}
	return msg
}

// Unwrap returns the underlying command error.
func (e *ExecError) Unwrap() error { return e.Err }

// Exec runs a command in a running service and returns its stdout. A failure
// includes the command's stderr, which never contains a secret.
func (d DockerCLI) Exec(ctx context.Context, hubFolder, service string, args ...string) ([]byte, error) {
	return d.ExecInput(ctx, hubFolder, service, nil, args...)
}

// ExecInput is Exec with stdin. It is how a secret reaches a container without
// appearing in arguments, the environment or a file. A failure includes the
// command's stderr but never the stdin bytes.
func (d DockerCLI) ExecInput(ctx context.Context, hubFolder, service string, stdin []byte, args ...string) ([]byte, error) {
	composeArgs := append([]string{"compose", "exec", "-T", service}, args...)
	cmd := exec.CommandContext(ctx, "docker", composeArgs...) //nolint:gosec // fixed subcommand and operator-chosen service and arguments.
	cmd.Dir = hubFolder
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, &ExecError{Service: service, Err: err, Stderr: stderr.String()}
	}
	return stdout.Bytes(), nil
}

func (d DockerCLI) logWriter() io.Writer {
	if d.Log == nil {
		return io.Discard
	}
	return d.Log
}

// composePS is the subset of `docker compose ps --format json` we need. JSON
// object keys are matched case-insensitively, so both v2 ("Service") and
// older ("service") spellings work.
type composePS struct {
	Service string `json:"Service"`
	State   string `json:"State"`
	Health  string `json:"Health"`
}

// parseComposePS accepts both a JSON array (Compose v2) and one JSON object per
// line (older versions).
func parseComposePS(data []byte) ([]ServiceStatus, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}

	var rows []composePS
	if err := json.Unmarshal(trimmed, &rows); err != nil {
		rows = nil
		for _, line := range strings.Split(string(trimmed), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var row composePS
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				return nil, fmt.Errorf("hubsetup: decode docker compose ps output: %w", err)
			}
			rows = append(rows, row)
		}
	}

	statuses := make([]ServiceStatus, 0, len(rows))
	for _, row := range rows {
		statuses = append(statuses, ServiceStatus(row))
	}
	return statuses, nil
}
