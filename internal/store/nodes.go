package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// Cache is the merkle skip index — the nodes and job_runs a rerun consults to
// decide what it does not have to do again.
//
// Bounded by COUNT and never by age: a fully-cached poll records no new node
// and refreshes no timestamp, so an age floor sweeps past a working
// pipeline's cache, the faster it polls the sooner it loses it.
type Cache interface {
	// RecordChainSucceeded adds a whole chain to the skip index.
	// ForgetChain removes it: a chain that ran again and failed — a --force
	// rerun, a hook — must not be skipped on the strength of the older
	// success. Failure is a removal rather than a row because the index
	// holds only what a rerun may skip; a failed run's classification lives
	// on its run and its nodes, and a job failing through fresh content
	// every time must not be able to crowd the green chains out of a
	// count-capped table.
	RecordChainSucceeded(ctx context.Context, jobName, rootHash string) error
	ForgetChain(ctx context.Context, jobName, rootHash string) error
	HasSucceededBatch(ctx context.Context, jobName string, rootHashes []string) (map[string]bool, error)
	RecordNode(ctx context.Context, node NodeRecord, jobName string, status NodeStatus, result map[string]any, execErr error) error
	HasNodeSucceeded(ctx context.Context, jobName, hash string) (bool, error)
	// HasNodesSucceeded is HasNodeSucceeded for many hashes in one read; a
	// hash that has not succeeded is absent rather than false.
	HasNodesSucceeded(ctx context.Context, jobName string, hashes []string) (map[string]bool, error)
	ListNodes(ctx context.Context, jobName string, limit int) ([]NodeRow, error)
	NodesByHash(ctx context.Context, hashes []string) (map[string]NodeRow, error)
}

// NodeRecord is the subset of a merkle plan node's fields a driver persists.
// It's a plain data shape rather than an import of merkle.Node so this leaf
// package doesn't need to depend on the planner — callers convert their own
// Node type into one of these.
type NodeRecord struct {
	Hash       string
	ParentHash string
	Kind       string
	StepIndex  int
	Resource   string // resource name (get/put) or task name (task); metadata only
	Content    map[string]any
}

// NodeStatus is how a step's node ended: running while an agent step is in flight, otherwise the outcome.Class the step earned.
type NodeStatus string

// The statuses a node is stored with; they equal outcome.Class's strings, which store cannot import.
const (
	NodeRunning   NodeStatus = "running"
	NodeSucceeded NodeStatus = "succeeded"
	NodeFailed    NodeStatus = "failed"
	NodeErrored   NodeStatus = "errored"
	NodeAborted   NodeStatus = "aborted"
)

// NodeRow is one recorded step, with whatever the step produced.
type NodeRow struct {
	Hash      string
	Kind      string
	JobName   string
	Resource  string
	StepIndex int
	Status    NodeStatus
	Error     string
	Result    string
	CreatedAt time.Time
	// Content and ParentHash are what the hash is MADE of — populated by
	// NodesByHash (the node-detail read), left empty by the list queries,
	// whose callers want a table row rather than a whole content map.
	Content    string
	ParentHash string
}

// ContentKey is the interning key for node_content: a hash OF the content
// bytes.
//
// Its own hash rather than the node's, because a node hash folds in its parent
// — two byte-identical steps in different chains must share one row, and
// under a node hash they could not.
func ContentKey(content []byte) string {
	sum := sha256.Sum256(content)

	return hex.EncodeToString(sum[:])
}
