package service

import "github.com/riverqueue/river"

// JobKindSpec pairs a River job kind with the queue its inserts land on.
type JobKindSpec struct {
	// Args is a zero value of the job's argument type; Args.Kind() is the River job kind.
	Args river.JobArgs
	// Queue is the River queue the kind is inserted on by the event path.
	Queue string
	// ReconcileQueue is the second, lower-concurrency queue the same kind is inserted on when the
	// work is repaired historical data rather than event-driven, or "" for kinds with no such lane.
	//
	// A kind, not a worker, is what River registers, so the same worker serves both lanes and the
	// queue is purely a concurrency budget. That is the entire mechanism keeping a large repair
	// backlog from starving a record submitted right now: the two lanes draw from different
	// MaxWorkers.
	ReconcileQueue string
}

// Kind returns the River job kind this spec describes.
func (s JobKindSpec) Kind() string { return s.Args.Kind() }

// JobKindSpecs enumerates the Hub's River job kinds and the queues they are inserted on. It is the
// declaration the API's queue-depth poller derives from, and the reference the parity test in
// internal/workers checks hub-worker's registration against.
//
// hub-worker's registration (workers.NewRiverWorkersAndQueues) deliberately still names its queues
// itself, because it attaches a per-enrichment MaxWorkers that this list has no notion of. So the
// two are kept consistent by assertion, not by derivation — the parity test is what fails when they
// drift, and it is the reason adding a kind here is safe.
//
// The API inserts every kind below but works none of them: its River client is insert-only, so
// hub-worker owns registration. Adding a kind here without registering a worker for it strands its
// jobs, which is exactly what that test catches.
func JobKindSpecs() []JobKindSpec {
	return []JobKindSpec{
		{Args: WebhookDispatchArgs{}, Queue: river.QueueDefault},
		{
			Args: FeedbackEmbeddingArgs{}, Queue: EmbeddingsQueueName,
			ReconcileQueue: EmbeddingsReconcileQueueName,
		},
		{
			Args: FeedbackTranslationArgs{}, Queue: TranslationsQueueName,
			ReconcileQueue: TranslationsReconcileQueueName,
		},
		{Args: TenantTranslationBackfillArgs{}, Queue: TranslationBackfillsQueueName},
		{
			Args: FeedbackSentimentArgs{}, Queue: SentimentsQueueName,
			ReconcileQueue: SentimentsReconcileQueueName,
		},
		{
			Args: FeedbackEmotionsArgs{}, Queue: EmotionsQueueName,
			ReconcileQueue: EmotionsReconcileQueueName,
		},
		{Args: FeedbackRecordsPurgeArgs{}, Queue: FeedbackRecordsPurgeQueueName},
		{Args: EmbeddingReconcileArgs{}, Queue: EmbeddingReconcileQueueName},
		{Args: EnrichmentReconcileArgs{}, Queue: EnrichmentReconcileQueueName},
		{Args: TaxonomyClassificationArgs{}, Queue: TaxonomyClassificationQueueName},
		{Args: TaxonomyDispatchArgs{}, Queue: TaxonomyDispatchQueueName},
	}
}

// JobQueueNames returns the distinct River queue names from JobKindSpecs, in declaration order.
// Several kinds may share a queue, so callers that need queues rather than kinds use this.
func JobQueueNames() []string {
	return distinctQueues(JobKindSpecs())
}

// distinctQueues lists every queue any kind is inserted on — live and reconcile lanes alike — in
// declaration order and without repeats. The reconcile lanes belong on the depth gauge for the
// same reason the live ones do: a sweep that is enqueueing but not draining is exactly what an
// operator needs to see. Taking the specs as a parameter keeps the dedup reachable from a test.
func distinctQueues(specs []JobKindSpec) []string {
	seen := make(map[string]struct{}, len(specs))
	queues := make([]string, 0, len(specs))

	add := func(queue string) {
		if queue == "" {
			return
		}

		if _, ok := seen[queue]; ok {
			return
		}

		seen[queue] = struct{}{}
		queues = append(queues, queue)
	}

	for _, spec := range specs {
		add(spec.Queue)
		add(spec.ReconcileQueue)
	}

	return queues
}
