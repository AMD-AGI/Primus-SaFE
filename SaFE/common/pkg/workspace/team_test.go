/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workspace

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// teamWorkspace returns a workspace bound to the teams.
func teamWorkspace(name string, teams ...v1.WorkspaceTeam) *v1.Workspace {
	return &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.WorkspaceSpec{Teams: teams}}
}

// newTeamReader returns a fake client over the workspaces with TeamIndex registered.
func newTeamReader(t *testing.T, workspaces ...*v1.Workspace) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	builder := fake.NewClientBuilder().WithScheme(scheme).WithIndex(&v1.Workspace{}, TeamIndex, TeamIndexFunc)
	for _, w := range workspaces {
		builder = builder.WithObjects(w)
	}
	return builder.Build()
}

// Failed team lookups are logged once per interval; the others are counted for the next log.
func TestLogTeamLookupErrorIsThrottled(t *testing.T) {
	teamLookupLog.Lock()
	teamLookupLog.last, teamLookupLog.suppressed = time.Time{}, 0
	teamLookupLog.Unlock()
	err := errors.New("index not ready")
	LogTeamLookupError(err, "t1")
	LogTeamLookupError(err, "t2")
	LogTeamLookupError(err, "t3")
	teamLookupLog.Lock()
	require.Equal(t, 2, teamLookupLog.suppressed)
	teamLookupLog.last = time.Now().Add(-teamLookupLogInterval)
	teamLookupLog.Unlock()
	LogTeamLookupError(err, "t4")
	teamLookupLog.Lock()
	defer teamLookupLog.Unlock()
	require.Zero(t, teamLookupLog.suppressed)
}

// The index lists each bound team once, and nothing for other objects or workspaces without teams.
func TestTeamIndexFunc(t *testing.T) {
	require.Nil(t, TeamIndexFunc(&v1.Cluster{}))
	require.Nil(t, TeamIndexFunc(teamWorkspace("ws")))
	got := TeamIndexFunc(teamWorkspace("ws",
		v1.WorkspaceTeam{Name: "t1"}, v1.WorkspaceTeam{Name: ""},
		v1.WorkspaceTeam{Name: "t2", Role: v1.WorkspaceTeamManager}, v1.WorkspaceTeam{Name: "t1"}))
	require.Equal(t, []string{"t1", "t2"}, got)
}

// The index is registered on the Workspace kind of the indexer.
func TestSetupTeamIndex(t *testing.T) {
	var field string
	var object client.Object
	indexer := fieldIndexerFunc(func(_ context.Context, obj client.Object, f string, _ client.IndexerFunc) error {
		object, field = obj, f
		return nil
	})
	require.NoError(t, SetupTeamIndex(context.Background(), indexer))
	require.Equal(t, TeamIndex, field)
	require.IsType(t, &v1.Workspace{}, object)
	failing := fieldIndexerFunc(func(context.Context, client.Object, string, client.IndexerFunc) error {
		return errors.New("started")
	})
	require.Error(t, SetupTeamIndex(context.Background(), failing))
}

// fieldIndexerFunc adapts a function to client.FieldIndexer.
type fieldIndexerFunc func(ctx context.Context, obj client.Object, field string, extract client.IndexerFunc) error

// IndexField calls the function.
func (f fieldIndexerFunc) IndexField(ctx context.Context, obj client.Object, field string, extract client.IndexerFunc) error {
	return f(ctx, obj, field, extract)
}

// ListByTeam returns the workspaces bound to the team, nothing for an empty name, and the read error.
func TestListByTeam(t *testing.T) {
	reader := newTeamReader(t,
		teamWorkspace("ws-a", v1.WorkspaceTeam{Name: "t1"}),
		teamWorkspace("ws-b", v1.WorkspaceTeam{Name: "t1", Role: v1.WorkspaceTeamManager}, v1.WorkspaceTeam{Name: "t2"}),
		teamWorkspace("ws-c", v1.WorkspaceTeam{Name: "t2"}),
		teamWorkspace("ws-d"))
	names := func(list []v1.Workspace) []string {
		var result []string
		for _, w := range list {
			result = append(result, w.Name)
		}
		return result
	}

	list, err := ListByTeam(context.Background(), reader, "t1")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"ws-a", "ws-b"}, names(list))
	list, err = ListByTeam(context.Background(), reader, "unbound")
	require.NoError(t, err)
	require.Empty(t, list)
	list, err = ListByTeam(context.Background(), reader, "")
	require.NoError(t, err)
	require.Nil(t, list)

	failing := interceptor.NewClient(reader, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("index not ready")
		},
	})
	_, err = ListByTeam(context.Background(), failing, "t1")
	require.Error(t, err)
}

// TeamWorkspaces maps each bound workspace to the role of the team, member when unset.
func TestTeamWorkspaces(t *testing.T) {
	reader := newTeamReader(t,
		teamWorkspace("ws-a", v1.WorkspaceTeam{Name: "t1"}),
		teamWorkspace("ws-b", v1.WorkspaceTeam{Name: "t1", Role: v1.WorkspaceTeamManager}),
		teamWorkspace("ws-c", v1.WorkspaceTeam{Name: "t2"}))

	got, err := TeamWorkspaces(context.Background(), reader, "t1")
	require.NoError(t, err)
	require.Equal(t, map[string]v1.WorkspaceTeamRole{
		"ws-a": v1.WorkspaceTeamMember, "ws-b": v1.WorkspaceTeamManager}, got)
	got, err = TeamWorkspaces(context.Background(), reader, "")
	require.NoError(t, err)
	require.Empty(t, got)

	failing := interceptor.NewClient(reader, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("index not ready")
		},
	})
	_, err = TeamWorkspaces(context.Background(), failing, "t1")
	require.Error(t, err)
}

// Team names must be DNS-1123 labels.
func TestValidateTeamName(t *testing.T) {
	for _, name := range []string{"ml-leads", "t1", "a"} {
		require.NoError(t, ValidateTeamName(name), name)
	}
	for _, name := range []string{"", "Bad_Team", "-lead", "lead-", "has space"} {
		require.Error(t, ValidateTeamName(name), name)
	}
}

// A binding role is empty, member or manager.
func TestValidateTeamRole(t *testing.T) {
	for _, role := range []v1.WorkspaceTeamRole{"", v1.WorkspaceTeamMember, v1.WorkspaceTeamManager} {
		require.NoError(t, ValidateTeamRole(role), string(role))
	}
	require.ErrorContains(t, ValidateTeamRole("owner"), "invalid role")
}

// An access policy is empty, closed or approval.
func TestValidateAccessPolicy(t *testing.T) {
	for _, policy := range []v1.WorkspaceAccessPolicy{"", v1.WorkspaceAccessClosed, v1.WorkspaceAccessApproval} {
		require.NoError(t, ValidateAccessPolicy(policy), string(policy))
	}
	require.ErrorContains(t, ValidateAccessPolicy("open"), "invalid accessPolicy")
}

// The validation of bindings reports one error per problem, each naming its binding.
func TestValidateTeams(t *testing.T) {
	require.NoError(t, ValidateTeams(nil))
	require.NoError(t, ValidateTeams([]v1.WorkspaceTeam{{Name: "t1"}, {Name: "t2", Role: v1.WorkspaceTeamManager}}))

	err := ValidateTeams([]v1.WorkspaceTeam{
		{Name: "t1"}, {Name: "t1"}, {Name: "Bad_Team"}, {Name: "t2", Role: "owner"}})
	require.Error(t, err)
	require.ErrorContains(t, err, "teams[1]: team \"t1\" is bound more than once")
	require.ErrorContains(t, err, "teams[2]: invalid team name")
	require.ErrorContains(t, err, "teams[3]: invalid role")
	require.NotContains(t, err.Error(), "teams[0]")
}
