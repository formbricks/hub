package main

import "github.com/riverqueue/river"

// Every client can win the shared River election. Keep all periodic schedules on both clients;
// only execution queues and the client identity differ.
func embeddingRiverConfig(core *river.Config, queues map[string]river.QueueConfig) *river.Config {
	embedding := *core

	embedding.Queues = queues
	if embedding.ID != "" {
		embedding.ID += "-embeddings"
	}

	return &embedding
}
