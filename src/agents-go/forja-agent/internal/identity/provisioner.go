package identity

import (
	"context"
	"fmt"
	"strings"
)

// Provisioner creates a Forgejo user when the directory has one but Forgejo
// does not. The legacy agent shells into the Forgejo container
// (`forgejo admin user create`); that mechanism is preserved behind this
// interface so it can be replaced without touching the HTTP contract.
type Provisioner interface {
	CreateUser(ctx context.Context, username, email, fullName string) error
}

// DockerProvisioner runs the Forgejo admin command inside the container.
type DockerProvisioner struct {
	Container string
	Runner    Runner
	Docker    string
}

// CreateUser implements Provisioner.
func (d DockerProvisioner) CreateUser(ctx context.Context, username, email, fullName string) error {
	container := d.Container
	if container == "" {
		container = "cloudif-forgejo"
	}
	docker := d.Docker
	if docker == "" {
		docker = "docker"
	}
	runner := d.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	_, stderr, err := runner.Run(ctx, docker, "exec", container, "forgejo", "admin", "user", "create",
		"--username", username,
		"--email", email,
		"--fullname", fullName,
		"--random-password",
		"--must-change-password=false",
	)
	if err != nil {
		return fmt.Errorf("identity: forgejo admin user create %s: %w (%s)", username, err, strings.TrimSpace(stderr))
	}
	return nil
}
