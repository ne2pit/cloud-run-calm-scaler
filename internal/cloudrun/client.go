// Package cloudrun reads and sets the manual instance count of Cloud Run services.
package cloudrun

import (
	"context"
	"fmt"

	"google.golang.org/api/option"
	run "google.golang.org/api/run/v2"
)

// Client wraps the Cloud Run Admin API v2.
type Client struct {
	svc    *run.ProjectsLocationsServicesService
	prefix string
}

// NewClient creates a client using Application Default Credentials.
func NewClient(ctx context.Context, project, region string, opts ...option.ClientOption) (*Client, error) {
	opts = append([]option.ClientOption{option.WithScopes(run.CloudPlatformScope)}, opts...)
	svc, err := run.NewService(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("run client: %w", err)
	}
	return &Client{
		svc:    svc.Projects.Locations.Services,
		prefix: fmt.Sprintf("projects/%s/locations/%s/services/", project, region),
	}, nil
}

// State is the scaling state of a service.
type State struct {
	Manual bool   // scaling mode is MANUAL
	Mode   string // MANUAL or AUTOMATIC
	Count  int64  // manual instance count; 0 when not manual
}

// State returns the service's scaling mode and manual instance count.
func (c *Client) State(ctx context.Context, service string) (State, error) {
	s, err := c.svc.Get(c.prefix + service).Context(ctx).Do()
	if err != nil {
		return State{}, fmt.Errorf("get service: %w", err)
	}
	st := State{Mode: "AUTOMATIC"}
	if s.Scaling != nil && s.Scaling.ScalingMode != "" {
		st.Mode = s.Scaling.ScalingMode
	}
	if st.Mode == "MANUAL" {
		st.Manual, st.Count = true, s.Scaling.ManualInstanceCount
	}
	return st, nil
}

// SetInstances patches only scaling.manualInstanceCount and returns the
// long-running operation name. It does not wait for the operation.
func (c *Client) SetInstances(ctx context.Context, service string, count int64) (string, error) {
	patch := &run.GoogleCloudRunV2Service{
		Scaling: &run.GoogleCloudRunV2ServiceScaling{
			ManualInstanceCount: count,
			// Without this a count of 0 would be dropped from the JSON body.
			ForceSendFields: []string{"ManualInstanceCount"},
		},
	}
	op, err := c.svc.Patch(c.prefix+service, patch).
		UpdateMask("scaling.manualInstanceCount").
		Context(ctx).
		Do()
	if err != nil {
		return "", fmt.Errorf("patch instance count to %d: %w", count, err)
	}
	return op.Name, nil
}
