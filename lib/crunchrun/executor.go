// Copyright (C) The Arvados Authors. All rights reserved.
//
// SPDX-License-Identifier: AGPL-3.0
package crunchrun

import (
	"context"
	"io"

	"git.arvados.org/arvados.git/sdk/go/arvados"
)

type bindmount struct {
	HostPath string
	ReadOnly bool
}

type containerSpec struct {
	Image          string
	VCPUs          int
	RAM            int64
	WorkingDir     string
	Env            map[string]string
	BindMounts     map[string]bindmount
	Command        []string
	EnableNetwork  bool
	GPUStack       string
	GPUDeviceCount int
	NetworkMode    string // docker network mode, normally "default"
	CgroupParent   string
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
}

// containerExecutor is an interface to a container runtime
// (docker/singularity).
type containerExecutor interface {
	// LoadImage loads the image from the given tarball such that
	// it can be used to create/start a container, and returns the
	// image reference to pass to Create as containerSpec.Image.
	// That is usually imageID, but can differ when the runtime
	// stores the image under a different ID than the one recorded
	// in the image collection.
	LoadImage(imageID string, imageTarballPath string, container arvados.Container, keepMount string,
		containerClient *arvados.Client) (string, error)

	// Wait for the container process to finish, and return its
	// exit code. If applicable, also remove the stopped container
	// before returning.
	Wait(context.Context) (int, error)

	// Create a container, but don't start it yet.
	Create(containerSpec) error

	// Start the container
	Start() error

	// Process ID of a process in the container.  Return 0 if
	// container is finished or no process has started yet.
	Pid() int

	// Stop the container immediately
	Stop() error

	// Release resources (temp dirs, stopped containers)
	Close()

	// Name and version of runtime engine ("docker 20.10.16", "singularity-ce version 3.9.9")
	Runtime() string

	GatewayTarget
}
