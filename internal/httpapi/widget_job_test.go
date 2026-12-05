package httpapi

import (
	"time"

	"cloudferry/internal/store"
)

func storeJobForWidget() store.Job {
	return store.Job{
		ID: "widget-job", Status: store.StatusRunning, Group: "g-widget",
		Source: "cf_a1:", Dest: "/downloads/widget", CreatedAt: time.Now().UTC(),
		Stats: store.Stats{Bytes: 512, TotalBytes: 1024, Speed: 500},
	}
}
