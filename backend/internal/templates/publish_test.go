package templates

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestSnapshotImageIDs(t *testing.T) {
	const (
		imgA = "12345678-1234-4abc-8abc-123456789abc"
		imgB = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	)
	snapshot := projects.Snapshot{
		Files: []projects.SnapshotFile{
			{Path: "main.tex", Kind: "doc"},
			{Path: "a.png", Kind: "file", Image: &projects.SnapshotImage{ObjectID: imgA}},
			{Path: "a2.png", Kind: "file", Image: &projects.SnapshotImage{ObjectID: imgA}},
			{Path: "builtin.png", Kind: "file", Image: &projects.SnapshotImage{Builtin: "builtin"}},
			{Path: "b.png", Kind: "file", Image: &projects.SnapshotImage{ObjectID: imgB}},
		},
	}
	got := snapshotImageIDs(snapshot)
	want := []string{imgA, imgB}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestCanManageWithMergedManagersAndAdmins(t *testing.T) {
	const (
		mgr   = "0123456789abcdef01234567"
		adm   = "fedcba9876543210fedcba98"
		other = "111111111111111111111111"
	)
	build := func(context.Context, string, string, string) (projects.Snapshot, []byte, error) {
		return projects.Snapshot{}, nil, nil
	}
	render := func(context.Context, string, string, string) ([]byte, []byte, error) {
		return nil, nil, nil
	}
	svc, err := New(&sql.DB{}, &projects.Service{}, build, render, ","+mgr+" , "+adm+","+mgr+",", "")
	if err != nil {
		t.Fatal(err)
	}
	if !svc.CanManage(mgr) || !svc.CanManage(adm) || svc.CanManage(other) {
		t.Fatalf("unexpected CanManage results: mgr=%v adm=%v other=%v", svc.CanManage(mgr), svc.CanManage(adm), svc.CanManage(other))
	}
}
