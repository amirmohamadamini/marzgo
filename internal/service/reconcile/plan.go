package reconcile

import (
	"maps"
	"slices"

	"marzgo/internal/domain"
)

// Plan validates all inbound tags and deduplicates users and tags before reconciliation.
func Plan(users []domain.User, knownTags map[string]struct{}) ([]domain.User, error) {
	missing := make(map[string]struct{})
	for _, user := range users {
		for _, tag := range user.Tags {
			if _, ok := knownTags[tag]; !ok {
				missing[tag] = struct{}{}
			}
		}
	}
	if len(missing) > 0 {
		return nil, domain.UnknownTagsError(slices.Sorted(maps.Keys(missing)))
	}

	targets := make([]domain.User, 0, len(users))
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
