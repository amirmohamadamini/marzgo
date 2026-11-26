// Package snapshot prepares desired user memberships for reconciliation.
package snapshot

import (
	"fmt"
	"sort"
)

// Target is the identity and ordered inbound tags of a decoded UserData entry.
type Target struct {
	ID       uint32
	Username string
	Key      string
	Tags     []string
}

// UnknownTagsError lists all unregistered tags in sorted order.
type UnknownTagsError []string

func (e UnknownTagsError) Error() string {
	return fmt.Sprintf("unknown inbound tags: %q", []string(e))
}

// PlanCold prepares the ordered targets of a full RepopulateUsers snapshot
// when both stored users and prior targets are empty. Backend reconciliation
// happens after this step and must also process targets with no tags.
func PlanCold(users []Target, knownTags map[string]struct{}) ([]Target, error) {
	missing := make(map[string]struct{})
	for _, user := range users {
		for _, tag := range user.Tags {
			if _, ok := knownTags[tag]; !ok {
				missing[tag] = struct{}{}
			}
		}
	}
	if len(missing) > 0 {
		tags := make(UnknownTagsError, 0, len(missing))
		for tag := range missing {
			tags = append(tags, tag)
		}
		sort.Strings(tags)
		return nil, tags
	}

	targets := make([]Target, 0, len(users))
	positions := make(map[uint32]int, len(users))
	for _, user := range users {
		seen := make(map[string]struct{}, len(user.Tags))
		tags := make([]string, 0, len(user.Tags))
		for _, tag := range user.Tags {
			if _, found := seen[tag]; !found {
				seen[tag] = struct{}{}
				tags = append(tags, tag)
			}
		}
		user.Tags = tags
		if index, found := positions[user.ID]; found {
			targets[index] = user
		} else {
			positions[user.ID] = len(targets)
			targets = append(targets, user)
		}
	}
	return targets, nil
}
