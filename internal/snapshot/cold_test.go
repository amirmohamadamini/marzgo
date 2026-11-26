package snapshot

import (
	"errors"
	"reflect"
	"strconv"
	"testing"
)

func TestPlanCold(t *testing.T) {
	known := map[string]struct{}{"a": {}, "b": {}}
	users := []Target{
		{7, "first", "old", []string{"a"}},
		{0, "", "", nil},
		{9, "drop", "key", []string{"a"}},
		{7, "renamed", "new", []string{"b", "a", "b"}},
		{9, "drop", "key", nil},
	}
	targets, err := PlanCold(users, known)
	want := []Target{
		{7, "renamed", "new", []string{"b", "a"}},
		{0, "", "", []string{}},
		{9, "drop", "key", []string{}},
	}
	if err != nil || !reflect.DeepEqual(targets, want) {
		t.Fatalf("PlanCold() = %#v, %v; want %#v", targets, err, want)
	}
	users[3].Tags[0] = "edited"
	if targets[0].Tags[0] != "b" {
		t.Fatal("target tags changed after editing the input")
	}
}

func TestPlanColdRejectsUnknownTagsEvenInSupersededEntries(t *testing.T) {
	users := []Target{
		{ID: 1, Tags: []string{"ok", "z", "a", "z"}},
		{ID: 1, Tags: []string{"ok"}},
	}
	got, err := PlanCold(users, map[string]struct{}{"ok": {}})
	var missing UnknownTagsError
	if got != nil || !errors.As(err, &missing) || !reflect.DeepEqual(missing, UnknownTagsError{"a", "z"}) {
		t.Fatalf("expected no targets and sorted unknown tags [a z], got %v, %v", got, err)
	}
}

func TestPlanColdEmpty(t *testing.T) {
	if targets, err := PlanCold(nil, nil); len(targets) != 0 || err != nil {
		t.Fatalf("empty snapshot produced %v, %v", targets, err)
	}
}

func BenchmarkPlanCold(b *testing.B) {
	tags := []string{"vpn", "vpn2", "vpn3"}
	known := map[string]struct{}{"vpn": {}, "vpn2": {}, "vpn3": {}}
	for _, count := range []int{3000, 10000} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			users := make([]Target, count)
			for i := range users {
				id := strconv.Itoa(i)
				users[i] = Target{uint32(i), "user" + id, "key" + id, tags}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if targets, err := PlanCold(users, known); err != nil || len(targets) != count {
					b.Fatal("failed to plan complete snapshot", err)
				}
			}
		})
	}
}
