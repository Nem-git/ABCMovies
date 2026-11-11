// Package store implements the core store: Open/Close plus the public,
// proto-free domain surface. Domain files live under ./sqlite.
package store

import "github.com/Nem-git/ABCMovies/internal/core/internal/store/sqlite"

// Errors re-exported from the SQLite implementation for stable call sites.
var (
	ErrNotFound                  = sqlite.ErrNotFound
	ErrAlreadyInitialized        = sqlite.ErrAlreadyInitialized
	ErrDuplicateVerifiedIdentity = sqlite.ErrDuplicateVerifiedIdentity
)

type Store = sqlite.Store

func Open(path string) (*Store, error) { return sqlite.Open(path) }

// Types re-exported so call sites keep a single import path.
type User = sqlite.User
type Session = sqlite.Session
type Source = sqlite.Source
type LibraryTitle = sqlite.LibraryTitle
type LibraryTitleInput = sqlite.LibraryTitleInput
type LibrarySyncState = sqlite.LibrarySyncState
type LibraryListResult = sqlite.LibraryListResult
type Job = sqlite.Job

// ErrSyncInFlight is returned when a second sync job is started for a source
// that already has one running.
var ErrSyncInFlight = sqlite.ErrSyncInFlight

// Library proto-free mapped values re-exported for core.
const (
	LibraryOutcomeSuccess     = sqlite.LibraryOutcomeSuccess
	LibraryOutcomePartial     = sqlite.LibraryOutcomePartial
	LibraryOutcomeFailed      = sqlite.LibraryOutcomeFailed
	LibraryOutcomeInterrupted = sqlite.LibraryOutcomeInterrupted
	JobKindSync               = sqlite.JobKindSync
	JobStateRunning           = sqlite.JobStateRunning
	JobStateSucceeded         = sqlite.JobStateSucceeded
	JobStatePartial           = sqlite.JobStatePartial
	JobStateFailed            = sqlite.JobStateFailed
	JobStateInterrupted       = sqlite.JobStateInterrupted
	JobStateCancelled         = sqlite.JobStateCancelled
	JobPhaseConnecting        = sqlite.JobPhaseConnecting
	JobPhaseFetching          = sqlite.JobPhaseFetching
	JobPhaseStoring           = sqlite.JobPhaseStoring
	JobPhaseDone              = sqlite.JobPhaseDone

	LibraryTitleKindMovie  = sqlite.LibraryTitleKindMovie
	LibraryTitleKindSeries = sqlite.LibraryTitleKindSeries
	LibraryTitleKindOther  = sqlite.LibraryTitleKindOther

	LibraryAvailabilityAvailable   = sqlite.LibraryAvailabilityAvailable
	LibraryAvailabilityUnavailable = sqlite.LibraryAvailabilityUnavailable

	SourceStatusActive              = sqlite.SourceStatusActive
	SourceStatusNeedsReverification = sqlite.SourceStatusNeedsReverification
	SourceStatusError               = sqlite.SourceStatusError
	SourceStatusDisconnected        = sqlite.SourceStatusDisconnected
)

// SourceDisconnectedDetail is the safe detail string written for a
// source's titles when the source is removed (tombstone).
const SourceDisconnectedDetail = sqlite.SourceDisconnectedDetail
