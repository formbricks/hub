package repository

import (
	"testing"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/models"
)

func placedIDs(placed []placedDiscoveryCandidate) map[uuid.UUID]int {
	result := make(map[uuid.UUID]int, len(placed))
	for _, candidate := range placed {
		result[candidate.id] = candidate.level
	}

	return result
}

func TestPlaceDiscoveryCandidates(t *testing.T) {
	t.Parallel()

	top, mid, deep := uuid.New(), uuid.New(), uuid.New()
	live := []models.TaxonomyClassifyTopic{
		{ID: top, Label: "Billing", Aliases: []string{"Payments"}},
		{ID: mid, ParentID: &top, Label: "Invoices"},
		{ID: deep, ParentID: &mid, Label: "Invoice PDFs"},
	}
	removed := uuid.New()

	staged := func(parent *uuid.UUID, label string) stagedDiscoveryCandidate {
		return stagedDiscoveryCandidate{id: uuid.New(), parentID: parent, label: label}
	}

	rootProposal := staged(nil, "Onboarding")
	childOfProposal := staged(&rootProposal.id, "Welcome emails")
	underLive := staged(&mid, "Late fees")
	tooDeep := staged(&deep, "Duplicate charges") // Level 4 under a level-3 topic: still placeable.
	beyondLimit := staged(&tooDeep.id, "Duplicate charges on renewal")
	labelClash := staged(nil, "  billing ")
	aliasClash := staged(nil, "PAYMENTS")
	childOfClash := staged(&labelClash.id, "Refunds")
	excluded := staged(&top, "Coupons")
	orphan := staged(&removed, "Card declines")
	childOfOrphan := staged(&orphan.id, "3-D Secure")

	placed := placedIDs(placeDiscoveryCandidates(live, []string{"coupons"}, []stagedDiscoveryCandidate{
		childOfProposal, rootProposal, underLive, tooDeep, beyondLimit, labelClash, aliasClash, childOfClash,
		excluded, orphan, childOfOrphan,
	}))

	want := map[uuid.UUID]int{rootProposal.id: 1, childOfProposal.id: 2, underLive.id: 3, tooDeep.id: 4}
	if len(placed) != len(want) {
		t.Fatalf("placed %d proposals, want %d: %v", len(placed), len(want), placed)
	}

	for id, level := range want {
		if placed[id] != level {
			t.Errorf("proposal %s placed at level %d, want %d", id, placed[id], level)
		}
	}
}

func TestPlaceDiscoveryCandidatesOrdersParentsBeforeChildren(t *testing.T) {
	t.Parallel()

	parent := stagedDiscoveryCandidate{id: uuid.MustParse("ffffffff-ffff-4fff-bfff-ffffffffffff"), label: "Parent"}
	child := stagedDiscoveryCandidate{
		id: uuid.MustParse("00000000-0000-4000-8000-000000000001"), parentID: &parent.id, label: "Child",
	}

	placed := placeDiscoveryCandidates(nil, nil, []stagedDiscoveryCandidate{child, parent})
	if len(placed) != 2 || placed[0].id != parent.id || placed[1].id != child.id {
		t.Fatalf("placed %+v, want the parent first", placed)
	}
}

func TestLiveTopicLevelsIgnoresUnreachableTopics(t *testing.T) {
	t.Parallel()

	top, child, dangling, missing := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	levels := liveTopicLevels(map[uuid.UUID]*uuid.UUID{top: nil, child: &top, dangling: &missing})

	if levels[top] != 1 || levels[child] != 2 {
		t.Fatalf("levels = %v, want top 1 and child 2", levels)
	}

	if _, ok := levels[dangling]; ok {
		t.Fatal("a topic whose parent is not live must not get a level")
	}
}

func TestLiveTopicLevelsGivesACycleNoLevels(t *testing.T) {
	t.Parallel()

	top, first, second := uuid.New(), uuid.New(), uuid.New()
	levels := liveTopicLevels(map[uuid.UUID]*uuid.UUID{top: nil, first: &second, second: &first})

	if levels[top] != 1 {
		t.Fatalf("levels = %v, want top 1", levels)
	}

	for _, node := range []uuid.UUID{first, second} {
		if _, ok := levels[node]; ok {
			t.Fatalf("levels = %v: a topic on a cycle must not get a level", levels)
		}
	}
}

func TestPlaceDiscoveryCandidatesPublishesOneProposalPerMeaning(t *testing.T) {
	t.Parallel()

	first := stagedDiscoveryCandidate{id: uuid.MustParse("00000000-0000-4000-8000-000000000001"), label: "Late fees"}
	second := stagedDiscoveryCandidate{id: uuid.MustParse("00000000-0000-4000-8000-000000000002"), label: "late  FEES"}

	placed := placeDiscoveryCandidates(nil, nil, []stagedDiscoveryCandidate{second, first})
	if len(placed) != 1 {
		t.Fatalf("placed %+v, want one proposal per meaning", placed)
	}
}
