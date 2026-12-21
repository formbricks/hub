package models

import (
	"slices"
	"testing"
	"time"
)

// TestUpdateFeedbackRecordRequest_ChangedFields verifies presence-based change detection: a member
// that is set — including an explicit null, which clears the column (ENG-8151) — is reported, and an
// absent one is not.
func TestUpdateFeedbackRecordRequest_ChangedFields(t *testing.T) {
	cases := []struct {
		name  string
		req   UpdateFeedbackRecordRequest
		field string
	}{
		{"value_id set", UpdateFeedbackRecordRequest{ValueID: OptionalOf("opt_a")}, "value_id"},
		{"value_id null", UpdateFeedbackRecordRequest{ValueID: OptionalNull[string]()}, "value_id"},
		{"value_number null", UpdateFeedbackRecordRequest{ValueNumber: OptionalNull[float64]()}, "value_number"},
		{"value_boolean null", UpdateFeedbackRecordRequest{ValueBoolean: OptionalNull[bool]()}, "value_boolean"},
		{"value_date null", UpdateFeedbackRecordRequest{ValueDate: OptionalNull[time.Time]()}, "value_date"},
		{"user_id null", UpdateFeedbackRecordRequest{UserID: OptionalNull[string]()}, "user_id"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name+" is reported", func(t *testing.T) {
			if got := testCase.req.ChangedFields(); !slices.Equal(got, []string{testCase.field}) {
				t.Fatalf("ChangedFields() = %v, want [%s]", got, testCase.field)
			}
		})
	}

	t.Run("absent members are omitted", func(t *testing.T) {
		text := "hi"

		got := (&UpdateFeedbackRecordRequest{ValueText: &text}).ChangedFields()
		if !slices.Equal(got, []string{"value_text"}) {
			t.Fatalf("ChangedFields() = %v, want [value_text]", got)
		}
	})
}

// TestUpdateFeedbackRecordRequest_FieldsChangedFrom verifies comparison-based change detection for
// the RFC 7396 members: a differing value or a null over a stored value is reported; an idempotent
// re-send of the same value, a null over an already-NULL column, and an absent member are not — so
// none of those fires an update event (ENG-8151).
func TestUpdateFeedbackRecordRequest_FieldsChangedFrom(t *testing.T) {
	oldID, oldUser := "opt_a", "user-a"
	oldNumber, oldBool := 3.0, true
	oldDate := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	stored := &FeedbackRecord{
		ValueID: &oldID, ValueNumber: &oldNumber, ValueBoolean: &oldBool, ValueDate: &oldDate, UserID: &oldUser,
	}
	empty := &FeedbackRecord{}

	cases := []struct {
		name  string
		req   UpdateFeedbackRecordRequest
		old   *FeedbackRecord
		field string // "" means nothing may be reported
	}{
		{"value_id changed", UpdateFeedbackRecordRequest{ValueID: OptionalOf("opt_b")}, stored, "value_id"},
		{"value_id unchanged", UpdateFeedbackRecordRequest{ValueID: OptionalOf("opt_a")}, stored, ""},
		{"value_id newly set", UpdateFeedbackRecordRequest{ValueID: OptionalOf("opt_b")}, empty, "value_id"},
		{"value_id cleared", UpdateFeedbackRecordRequest{ValueID: OptionalNull[string]()}, stored, "value_id"},
		{"value_id cleared twice", UpdateFeedbackRecordRequest{ValueID: OptionalNull[string]()}, empty, ""},
		{"value_number changed", UpdateFeedbackRecordRequest{ValueNumber: OptionalOf(4.0)}, stored, "value_number"},
		{"value_number unchanged", UpdateFeedbackRecordRequest{ValueNumber: OptionalOf(3.0)}, stored, ""},
		{"value_number cleared", UpdateFeedbackRecordRequest{ValueNumber: OptionalNull[float64]()}, stored, "value_number"},
		{"value_boolean changed", UpdateFeedbackRecordRequest{ValueBoolean: OptionalOf(false)}, stored, "value_boolean"},
		{"value_boolean cleared", UpdateFeedbackRecordRequest{ValueBoolean: OptionalNull[bool]()}, stored, "value_boolean"},
		{"value_boolean cleared twice", UpdateFeedbackRecordRequest{ValueBoolean: OptionalNull[bool]()}, empty, ""},
		{
			"value_date same instant in another zone is unchanged",
			UpdateFeedbackRecordRequest{ValueDate: OptionalOf(oldDate.In(time.FixedZone("UTC+2", 2*60*60)))},
			stored, "",
		},
		{"value_date cleared", UpdateFeedbackRecordRequest{ValueDate: OptionalNull[time.Time]()}, stored, "value_date"},
		{"user_id changed", UpdateFeedbackRecordRequest{UserID: OptionalOf("user-b")}, stored, "user_id"},
		{"user_id cleared", UpdateFeedbackRecordRequest{UserID: OptionalNull[string]()}, stored, "user_id"},
		{"user_id cleared twice", UpdateFeedbackRecordRequest{UserID: OptionalNull[string]()}, empty, ""},
		{"all absent", UpdateFeedbackRecordRequest{}, stored, ""},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := testCase.req.FieldsChangedFrom(testCase.old)

			want := []string{}
			if testCase.field != "" {
				want = []string{testCase.field}
			}

			if !slices.Equal(got, want) && (len(got) != 0 || len(want) != 0) {
				t.Fatalf("FieldsChangedFrom() = %v, want %v", got, want)
			}
		})
	}
}
