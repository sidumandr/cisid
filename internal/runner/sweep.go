package runner

import (
	"context"
	"errors"
	"fmt"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// ErrNoLabels is returned by Sweep when it is not told what to remove.
var ErrNoLabels = errors.New("sweep: no labels given")

// Swept counts what Sweep removed.
type Swept struct {
	Containers, Networks, Volumes int
}

// Any reports whether anything was removed.
func (s Swept) Any() bool { return s != Swept{} }

// Sweep removes every container, running or not, every network and every
// volume that carries all of labels. It is for what was left behind by a
// process that died before it could clean up. One that cannot be removed
// does not keep the others.
func (r *DockerRunner) Sweep(ctx context.Context, labels map[string]string) (Swept, error) {
	var swept Swept
	if len(labels) == 0 {
		return swept, ErrNoLabels
	}
	var errs []error
	removed := func(n *int, what, id string, err error) {
		switch {
		case err == nil:
			*n++
		case !cerrdefs.IsNotFound(err):
			errs = append(errs, fmt.Errorf("remove %s %s: %w", what, id, err))
		}
	}

	filters := client.Filters{}
	for k, v := range labels {
		filters = filters.Add("label", k+"="+v)
	}
	// Containers first: they hold on to the networks and volumes.
	containers, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		errs = append(errs, fmt.Errorf("list containers: %w", err))
	}
	for _, c := range containers.Items {
		if !carries(c.Labels, labels) {
			continue
		}
		_, err := r.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		removed(&swept.Containers, "container", c.ID, err)
	}

	networks, err := r.cli.NetworkList(ctx, client.NetworkListOptions{Filters: filters})
	if err != nil {
		errs = append(errs, fmt.Errorf("list networks: %w", err))
	}
	for _, n := range networks.Items {
		if !carries(n.Labels, labels) {
			continue
		}
		_, err := r.cli.NetworkRemove(ctx, n.ID, client.NetworkRemoveOptions{})
		removed(&swept.Networks, "network", n.Name, err)
	}

	volumes, err := r.cli.VolumeList(ctx, client.VolumeListOptions{Filters: filters})
	if err != nil {
		errs = append(errs, fmt.Errorf("list volumes: %w", err))
	}
	for _, v := range volumes.Items {
		if !carries(v.Labels, labels) {
			continue
		}
		_, err := r.cli.VolumeRemove(ctx, v.Name, client.VolumeRemoveOptions{Force: true})
		removed(&swept.Volumes, "volume", v.Name, err)
	}
	return swept, errors.Join(errs...)
}

// carries reports whether have holds all of want. The daemon filters by
// label already; what is removed for good is worth a second look.
func carries(have, want map[string]string) bool {
	for k, v := range want {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}
