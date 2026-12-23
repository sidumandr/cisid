package runner

import (
	"fmt"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestSweep(t *testing.T) {
	want := map[string]string{LabelFleet: "f1", LabelJob: "7"}
	mine := map[string]string{LabelFleet: "f1", LabelJob: "7", LabelAgent: "a1"}
	filters := client.Filters{}.Add("label", LabelFleet+"=f1", LabelJob+"=7")

	m := &mockDocker{}
	m.On("ContainerList", mock.Anything, client.ContainerListOptions{All: true, Filters: filters}).Return(client.ContainerListResult{Items: []container.Summary{
		{ID: "c1", Labels: mine}, {ID: "stuck", Labels: mine}, {ID: "gone", Labels: mine},
		{ID: "other", Labels: map[string]string{LabelFleet: "f2", LabelJob: "7"}},
	}}, nil).Once()
	m.On("ContainerRemove", mock.Anything, "c1", removeOpts).Return(client.ContainerRemoveResult{}, nil).Once()
	m.On("ContainerRemove", mock.Anything, "stuck", removeOpts).Return(client.ContainerRemoveResult{}, assert.AnError).Once()
	m.On("ContainerRemove", mock.Anything, "gone", removeOpts).
		Return(client.ContainerRemoveResult{}, fmt.Errorf("x: %w", cerrdefs.ErrNotFound)).Once()
	m.On("NetworkList", mock.Anything, client.NetworkListOptions{Filters: filters}).Return(client.NetworkListResult{Items: []network.Summary{
		{Network: network.Network{ID: "n1", Name: "cisid-job-7", Labels: mine}},
	}}, nil).Once()
	m.On("NetworkRemove", mock.Anything, "n1", client.NetworkRemoveOptions{}).Return(client.NetworkRemoveResult{}, nil).Once()
	m.On("VolumeList", mock.Anything, client.VolumeListOptions{Filters: filters}).Return(client.VolumeListResult{Items: []volume.Volume{
		{Name: "cisid-job-7", Labels: mine}, {Name: "cisid-cache-k", Labels: map[string]string{"cisid.cache": "k"}},
	}}, nil).Once()
	m.On("VolumeRemove", mock.Anything, "cisid-job-7", client.VolumeRemoveOptions{Force: true}).
		Return(client.VolumeRemoveResult{}, nil).Once()

	swept, err := newTestRunner(m).Sweep(t.Context(), want)
	require.ErrorIs(t, err, assert.AnError)
	assert.ErrorContains(t, err, "stuck")
	assert.Equal(t, Swept{Containers: 1, Networks: 1, Volumes: 1}, swept, "one that fails does not keep the others")
	m.AssertExpectations(t) // nothing without all of the labels was removed
}

func TestSweepNeedsLabels(t *testing.T) {
	m := &mockDocker{}
	_, err := newTestRunner(m).Sweep(t.Context(), nil)
	require.Error(t, err, "no labels would match everything on the host")
	m.AssertExpectations(t)
}
