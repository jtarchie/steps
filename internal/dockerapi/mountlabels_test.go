package dockerapi

import (
	"context"
	"maps"
	"strconv"
	"testing"
	"time"
)

// TestAMountsLabelsReachAVolumeDockerCreates: a named volume missing when the container is created is made by docker there and then, so a cache reaped between its CreateVolume and its mount comes back carrying the labels a later reap finds it by, rather than none.
func TestAMountsLabelsReachAVolumeDockerCreates(t *testing.T) {
	client := requireDaemon(t)

	labels := map[string]string{"steps.test.mount": t.Name()}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)

	for kind, create := range map[string]func(volume string) (string, error){
		"container": func(volume string) (string, error) {
			return client.CreateContainer(t.Context(), ContainerSpec{
				Image: testImage, Cmd: []string{"true"},
				Volumes: []Bind{{Source: "steps-test-work-" + suffix, Target: "/w", NoCopy: true}},
				Mounts:  []Bind{{Source: volume, Target: "/w/cache", NoCopy: true, Labels: labels}},
			})
		},
		"holder": func(volume string) (string, error) {
			return client.CreateHolder(t.Context(), "steps-test-mount-holder-"+suffix, testImage, nil, []Bind{{Source: volume, Target: "/cache", Labels: labels}})
		},
	} {
		volume := "steps-test-mount-" + kind + "-" + suffix

		id, err := create(volume)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}

		t.Cleanup(func() {
			ctx := context.WithoutCancel(t.Context())
			_ = client.RemoveContainer(ctx, id)
			_ = client.RemoveVolume(ctx, volume)
			_ = client.RemoveVolume(ctx, "steps-test-work-"+suffix)
		})

		made, err := client.InspectVolume(t.Context(), volume)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}

		if !maps.Equal(made.Labels, labels) {
			t.Errorf("%s: the volume docker made at the mount has labels %v, want %v", kind, made.Labels, labels)
		}
	}
}
