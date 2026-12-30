package events

import (
	"context"
	"testing"

	analytics "github.com/infracost/analytics-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingClient struct {
	names  []string
	extras [][]interface{}
}

func (r *recordingClient) Push(_ context.Context, event string, extra ...interface{}) {
	r.names = append(r.names, event)
	r.extras = append(r.extras, extra)
}

func TestTrackerFlattensPropertiesIntoSortedPairs(t *testing.T) {
	client := &recordingClient{}
	policySlug := "aws-gp2-volumes"

	err := analytics.TrackCloudIssueFixed(context.Background(), NewTracker(client), analytics.CloudIssueFixedProperties{
		OrgId:           "org-1",
		PolicyId:        "fp-1",
		PolicySlug:      &policySlug,
		Type:            analytics.CloudIssueFixedType_FinopsPolicy,
		RepoId:          "repo-1",
		ProjectName:     "p",
		ResourceAddress: "aws_ebs_volume.old",
	})

	require.NoError(t, err)
	assert.Equal(t, []string{"cloud-issue-fixed"}, client.names)
	assert.Equal(t, [][]interface{}{{
		"orgId", "org-1",
		"policyId", "fp-1",
		"policySlug", "aws-gp2-volumes",
		"projectName", "p",
		"repoId", "repo-1",
		"resourceAddress", "aws_ebs_volume.old",
		"type", "finops-policy",
	}}, client.extras)
}

func TestTrackerDropsUnmarshalableProperties(t *testing.T) {
	client := &recordingClient{}

	err := NewTracker(client).Track(context.Background(), analytics.EventInfracostError, map[string]any{"error": func() {}})

	require.NoError(t, err)
	assert.Empty(t, client.names)
}
