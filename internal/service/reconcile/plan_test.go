package reconcile

import (
	"errors"
	"reflect"
	"strconv"
	"testing"

	"marzgo/internal/domain"
)

func TestPlan(t *testing.T) {
	known := map[string]struct{}{"a": {}, "b": {}}
	users := []domain.User{
		{ID: 7, Username: "first", Key: "old", Tags: []string{"a"}},
		{ID: 0, Username: "", Key: "", Tags: nil},
		{ID: 9, Username: "drop", Key: "key", Tags: []string{"a"}},
		{ID: 7, Username: "renamed", Key: "new", Tags: []string{"b", "a", "b"}},
		{ID: 9, Username: "drop", Key: "key", Tags: nil},
	}
	targets, err := Plan(users, known)
	want := []domain.User{
		{ID: 7, Username: "renamed", Key: "new", Tags: []string{"b", "a"}},
		{ID: 0, Username: "", Key: "", Tags: []string{}},
		{ID: 9, Username: "drop", Key: "key", Tags: []string{}},
	}
	if err != nil || !reflect.DeepEqual(targets, want) {
		t.Fatalf("Plan() = %#v, %v; want %#v", targets, err, want)
	}
	users[3].Tags[0] = "edited"
	if targets[0].Tags[0] != "b" {
		t.Fatal("target tags changed after editing the input")
	}
}

func TestPlanRejectsUnknownTagsEvenInSupersededEntries(t *testing.T) {
	users := []domain.User{
		{ID: 1, Tags: []string{"ok", "z", "a", "z"}},
		{ID: 1, Tags: []string{"ok"}},
	}
	got, err := Plan(users, map[string]struct{}{"ok": {}})
	var missing domain.UnknownTagsError
	if got != nil || !errors.As(err, &missing) || !reflect.DeepEqual(missing, domain.UnknownTagsError{"a", "z"}) {
		t.Fatalf("expected no targets and sorted unknown tags [a z], got %v, %v", got, err)
	}
}

func TestPlanEmpty(t *testing.T) {
	if targets, err := Plan(nil, nil); len(targets) != 0 || err != nil {
		t.Fatalf("empty snapshot produced %v, %v", targets, err)
	}
}

func BenchmarkPlan(b *testing.B) {
	tags := []string{"vpn", "vpn2", "vpn3"}
	known := map[string]struct{}{"vpn": {}, "vpn2": {}, "vpn3": {}}
	for _, count := range []int{3000, 10000} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			users := make([]domain.User, count)
			for i := range users {
				id := strconv.Itoa(i)
				users[i] = domain.User{ID: uint32(i), Username: "user" + id, Key: "key" + id, Tags: tags}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if targets, err := Plan(users, known); err != nil || len(targets) != count {
					b.Fatal("failed to plan complete snapshot", err)
				}
			}
		})
	}
}
