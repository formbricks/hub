package tests

import (
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyBadAdmissionDoesNotBlockCommittedHealthyJob(t *testing.T) {
	bad := newLiveClassificationFixture(t, "admission-bad-admission")
	setTaxonomyAutomation(t, bad, true)
	insertIncomingRecord(t, bad)
	_, err := bad.harness.db.Exec(t.Context(), `DELETE FROM taxonomy_nodes WHERE run_id=$1`, bad.tree.runID)
	require.NoError(t, err)
	healthy := newClassificationJobFixture(t, "admission-healthy-job")
	queue := newTaxonomyQueue(t, healthy, &river.Config{})
	inserted, sweepErr := service.NewTaxonomyClassificationDispatcher(healthy.jobs, queue).Sweep(t.Context())

	var scheduled int
	require.NoError(t, healthy.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM river_job
 WHERE kind='taxonomy_classification' AND args->>'tenant_id'=$1 AND args->>'job_id'=$2`,
		healthy.tenant, healthy.job.ID.String()).Scan(&scheduled))
	require.NoError(t, sweepErr)
	require.Equal(t, 1, scheduled, "one invalid dataset must not block an unrelated committed job; inserted=%d", inserted)
}

func TestTaxonomyBadOldestPageDoesNotStarveLaterDataset(t *testing.T) {
	db := taxonomyTestDB(t)
	seedIncomingInventoryDatasets(t, db, models.TaxonomyDispatchLimit)
	healthy := newLiveClassificationFixture(t, "admission-later-healthy")
	setTaxonomyAutomation(t, healthy, true)
	insertIncomingRecord(t, healthy)
	queue := newTaxonomyQueue(t, healthy, &river.Config{})

	dispatcher := service.NewTaxonomyClassificationDispatcher(healthy.jobs, queue)
	for range 2 {
		_, err := dispatcher.Sweep(t.Context())
		require.NoError(t, err)
	}

	var admitted int
	require.NoError(t, db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_classification_jobs
 WHERE tenant_id=$1 AND kind='incoming'`, healthy.tenant).Scan(&admitted))
	require.Equal(t, 1, admitted, "a page of permanently invalid oldest datasets must not indefinitely monopolize every sweep")
}

func TestTaxonomyIncomingCanonicalEligibility(t *testing.T) {
	for _, item := range []struct {
		name, source, kind, text, metadata string
		included, excluded                 int64
	}{
		{"open", "formbricks_survey", "text", "Slow delivery", `{"question_type":"openText","answer_origin":"open_text"}`, 1, 0},
		{"csv", "csv", "text", "Unclear billing", `{}`, 1, 0},
		{
			"single_writein", "formbricks_survey", "categorical", "Slow delivery",
			`{"question_type":"multipleChoiceSingle","answer_origin":"write_in"}`, 1, 0,
		},
		{
			"rank_writein", "formbricks_survey", "number", "",
			`{"question_type":"ranking","answer_origin":"write_in","other_text":"Unclear billing"}`, 1, 0,
		},
		{"canned", "formbricks_survey", "categorical", "Slow delivery", `{"question_type":"multipleChoiceMulti","answer_origin":"choice"}`, 0, 0},
		{
			"ambiguous", "formbricks_survey", "categorical", "Old option",
			`{"question_type":"multipleChoiceSingle","answer_origin":"unknown"}`, 0, 0,
		},
		{"matrix", "formbricks_survey", "text", "Great", `{"question_type":"matrix"}`, 0, 0},
		{"unproven", "formbricks_survey", "text", "Might be a mapped label", `{}`, 0, 0},
		{"blank", "csv", "text", " \t\u00a0", `{}`, 0, 1},
	} {
		t.Run(item.name, func(t *testing.T) {
			fixture := newLiveClassificationFixture(t, "admission-incoming-eligibility")
			setTaxonomyAutomation(t, fixture, true)
			_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO feedback_records
 (source_type,field_id,field_type,value_text,value_number,tenant_id,submission_id,metadata)
 VALUES($1,'feedback',$2::field_type_enum,NULLIF($3,''),CASE WHEN $2='number' THEN 2 ELSE NULL END,$4,$5,$6::jsonb)`,
				item.source, item.kind, item.text, fixture.tenant, uuid.NewString(), item.metadata)
			require.NoError(t, err)
			job, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
			require.NoError(t, err)

			if item.included+item.excluded == 0 {
				require.Nil(t, job, "ineligible historical labels must not enter automatic processing")

				return
			}

			require.NotNil(t, job)
			require.Equal(t, item.included, job.RecordCount)
			require.Equal(t, item.excluded, job.ExcludedCount)
		})
	}
}
