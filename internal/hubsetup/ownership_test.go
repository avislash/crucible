package hubsetup

import (
	"context"
	"strings"
	"testing"
)

// fakeOwnershipDocker supplies only the two calls CheckOwnership makes. The
// embedded interface makes the rest of Docker available but unused, so a test
// that calls another method fails loudly.
type fakeOwnershipDocker struct {
	Docker

	volumeLabels  map[string]map[string]string
	volumeErr     error
	containers    []ContainerInfo
	containersErr error
}

func (d fakeOwnershipDocker) VolumeLabels(_ context.Context, name string) (map[string]string, bool, error) {
	if d.volumeErr != nil {
		return nil, false, d.volumeErr
	}
	labels, ok := d.volumeLabels[name]
	if !ok {
		return nil, false, nil
	}
	return labels, true, nil
}

func (d fakeOwnershipDocker) ProjectContainers(context.Context, string) ([]ContainerInfo, error) {
	return d.containers, d.containersErr
}

func TestCheckOwnershipFreshMachine(t *testing.T) {
	docker := fakeOwnershipDocker{}
	if err := CheckOwnership(context.Background(), docker, "/srv/hub", "hub-id"); err != nil {
		t.Fatalf("CheckOwnership() on a fresh machine = %v, want nil", err)
	}
}

func TestCheckOwnershipOwnResources(t *testing.T) {
	labels := map[string]string{HubFolderLabel: "/srv/hub", HubIDLabel: "hub-id"}
	docker := fakeOwnershipDocker{
		volumeLabels: map[string]map[string]string{PostgresVolumeName: labels},
		containers: []ContainerInfo{
			{Name: "crucible-hub-api-1", Labels: labels},
			{Name: "crucible-hub-postgres-1", Labels: labels},
		},
	}
	if err := CheckOwnership(context.Background(), docker, "/srv/hub", "hub-id"); err != nil {
		t.Fatalf("CheckOwnership() for this hub's resources = %v, want nil", err)
	}
}

func TestCheckOwnershipRefusesForeignVolume(t *testing.T) {
	docker := fakeOwnershipDocker{
		volumeLabels: map[string]map[string]string{
			PostgresVolumeName: {HubFolderLabel: "/other/hub", HubIDLabel: "other-id"},
		},
	}
	err := CheckOwnership(context.Background(), docker, "/srv/hub", "hub-id")
	if err == nil {
		t.Fatal("CheckOwnership() accepted another hub folder's volume")
	}
	for _, want := range []string{
		PostgresVolumeName,
		"/other/hub",
		"docker compose -f /other/hub/compose.yaml down -v",
		"--hub",
		"Nothing was changed",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not contain %q:\n%s", want, err)
		}
	}
}

func TestCheckOwnershipRefusesUnlabelledVolume(t *testing.T) {
	docker := fakeOwnershipDocker{
		volumeLabels: map[string]map[string]string{PostgresVolumeName: {}},
	}
	err := CheckOwnership(context.Background(), docker, "/srv/hub", "hub-id")
	if err == nil {
		t.Fatal("CheckOwnership() accepted an unlabelled volume")
	}
	for _, want := range []string{PostgresVolumeName, "no hub ownership labels"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not contain %q:\n%s", want, err)
		}
	}
}

func TestCheckOwnershipRefusesPartialLabels(t *testing.T) {
	// A folder label without the id cannot prove ownership: the id is what
	// changes when the folder is deleted and re-created.
	docker := fakeOwnershipDocker{
		volumeLabels: map[string]map[string]string{
			PostgresVolumeName: {HubFolderLabel: "/srv/hub"},
		},
	}
	err := CheckOwnership(context.Background(), docker, "/srv/hub", "hub-id")
	if err == nil {
		t.Fatal("CheckOwnership() accepted a volume with a matching folder but no hub id")
	}
	if !strings.Contains(err.Error(), "no hub id") {
		t.Errorf("error = %q, want it to say the hub id is missing", err)
	}
}

func TestCheckOwnershipRefusesForeignContainers(t *testing.T) {
	docker := fakeOwnershipDocker{
		containers: []ContainerInfo{
			{Name: "crucible-hub-api-1", Labels: map[string]string{
				HubFolderLabel: "/other/hub", HubIDLabel: "other-id",
			}},
		},
	}
	err := CheckOwnership(context.Background(), docker, "/srv/hub", "hub-id")
	if err == nil {
		t.Fatal("CheckOwnership() accepted another hub folder's containers")
	}
	for _, want := range []string{
		"crucible-hub-api-1",
		"/other/hub",
		"docker compose -f /other/hub/compose.yaml down -v",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not contain %q:\n%s", want, err)
		}
	}
}

func TestCheckOwnershipRefusesDifferentHubIDInSameFolder(t *testing.T) {
	docker := fakeOwnershipDocker{
		volumeLabels: map[string]map[string]string{
			PostgresVolumeName: {HubFolderLabel: "/srv/hub", HubIDLabel: "old-id"},
		},
	}
	err := CheckOwnership(context.Background(), docker, "/srv/hub", "new-id")
	if err == nil {
		t.Fatal("CheckOwnership() accepted a volume with a different hub id")
	}
	for _, want := range []string{
		"/srv/hub",
		"old-id",
		"docker compose -f /srv/hub/compose.yaml down -v",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not contain %q:\n%s", want, err)
		}
	}
}

func TestCheckOwnershipPropagatesDockerErrors(t *testing.T) {
	docker := fakeOwnershipDocker{volumeErr: context.DeadlineExceeded}
	if err := CheckOwnership(context.Background(), docker, "/srv/hub", "hub-id"); err == nil {
		t.Fatal("CheckOwnership() ignored a Docker error")
	}
}
