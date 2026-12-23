package hubsetup

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// The Compose project and its resources have fixed names, so every install on
// a machine uses the same Postgres volume. Ownership labels let a second
// install in another folder tell that volume apart from one it may safely
// reuse.
const (
	// ComposeProjectName is the `name:` value in deploy/hub/compose.yaml.
	ComposeProjectName = "crucible-hub"
	// PostgresVolumeName is the volume Compose creates for the project.
	PostgresVolumeName = ComposeProjectName + "_pgdata"
	// HubFolderLabel records the absolute hub folder that owns a resource.
	HubFolderLabel = "io.crucible.hub-folder"
	// HubIDLabel records the hub id saved in that folder's init-server.json.
	HubIDLabel = "io.crucible.hub-id"
)

// ExistingResource is one Docker resource the ownership check found.
type ExistingResource struct {
	// Kind is "volume" or "container".
	Kind   string
	Name   string
	Labels map[string]string
}

// OwnedBy reports whether the resource carries both ownership labels with this
// hub's folder and id.
func (r ExistingResource) OwnedBy(hubFolder, hubID string) bool {
	return r.Labels[HubFolderLabel] == hubFolder && r.Labels[HubIDLabel] == hubID
}

// CheckOwnership reports an error when the Compose project's Postgres volume
// or containers already exist but are not labelled as belonging to hubFolder
// and hubID. It changes nothing: the caller must not write files or start the
// stack when it fails. Resources from an older install carry no ownership
// labels and are refused too, because their database password cannot be known.
func CheckOwnership(ctx context.Context, docker Docker, hubFolder, hubID string) error {
	var found []ExistingResource

	labels, exists, err := docker.VolumeLabels(ctx, PostgresVolumeName)
	if err != nil {
		return err
	}
	if exists {
		found = append(found, ExistingResource{Kind: "volume", Name: PostgresVolumeName, Labels: labels})
	}

	containers, err := docker.ProjectContainers(ctx, ComposeProjectName)
	if err != nil {
		return err
	}
	for _, container := range containers {
		found = append(found, ExistingResource{Kind: "container", Name: container.Name, Labels: container.Labels})
	}

	var foreign []ExistingResource
	for _, resource := range found {
		if !resource.OwnedBy(hubFolder, hubID) {
			foreign = append(foreign, resource)
		}
	}
	if len(foreign) == 0 {
		return nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "refusing to start: Docker resources for Compose project %q already exist and do not belong to hub folder %s (hub id %s):\n",
		ComposeProjectName, hubFolder, hubID)
	for _, resource := range foreign {
		fmt.Fprintf(&b, "  %s %q: %s\n", resource.Kind, resource.Name, describeOwnershipLabels(resource.Labels))
	}
	b.WriteString("Starting here would reuse that Postgres volume, whose database password does not match this folder's .env. Nothing was changed.\n")
	if folders := foreignHubFolders(foreign); len(folders) > 0 {
		for _, folder := range folders {
			fmt.Fprintf(&b, "Remove the existing hub in %s with:\n  docker compose -f %s down -v\n",
				folder, ComposePath(folder))
		}
	} else {
		b.WriteString("No hub folder label is present on those resources; remove them with:\n")
		b.WriteString("  docker compose -p " + ComposeProjectName + " down -v\n")
	}
	b.WriteString("Otherwise point --hub at the folder that owns them.\n")
	return errors.New(b.String())
}

// foreignHubFolders returns the distinct, non-empty hub folder labels found on
// the refused resources, sorted for a stable message.
func foreignHubFolders(resources []ExistingResource) []string {
	seen := make(map[string]struct{})
	for _, resource := range resources {
		folder := strings.TrimSpace(resource.Labels[HubFolderLabel])
		if folder != "" {
			seen[folder] = struct{}{}
		}
	}
	folders := make([]string, 0, len(seen))
	for folder := range seen {
		folders = append(folders, folder)
	}
	sort.Strings(folders)
	return folders
}

// describeOwnershipLabels summarizes a resource's ownership labels for the
// refusal message. It never prints a secret: these labels hold a folder and an
// id only.
func describeOwnershipLabels(labels map[string]string) string {
	folder, hasFolder := labels[HubFolderLabel]
	id, hasID := labels[HubIDLabel]
	switch {
	case hasFolder && hasID:
		return fmt.Sprintf("hub folder %s, hub id %s", folder, id)
	case hasFolder:
		return fmt.Sprintf("hub folder %s, no hub id", folder)
	case hasID:
		return fmt.Sprintf("hub id %s, no hub folder", id)
	default:
		return "no hub ownership labels (created by an older install or another tool)"
	}
}
