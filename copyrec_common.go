package copyrec

import (
	"context"
	"os"
	"sync"
)

type DirAction int

const (
	// DirMatch copies the directory with all its entries.
	DirMatch DirAction = iota
	// DirFallThrough matches the entries of the directory one by one. The directory is created only
	// as a parent of a matched entry.
	DirFallThrough
	// DirSkip copies nothing from the directory.
	DirSkip
	// DirMatchFallThrough copies the directory itself, even if empty, and matches its entries one by one.
	DirMatchFallThrough
)

type Options struct {
	// Set UID for copied files/directories.
	UID *uint32

	// Set GID for copied files/directories.
	GID *uint32

	// Function decides should we match a directory while walking, fall through it to continue searching for matches or skip it.
	// If not defined, but matchFile is defined, then it always returns DirFallThrough.
	// If not defined and matchFile is undefined, then it always returns DirMatch.
	MatchDir func(path string) (DirAction, error)

	// Function decides whether should we match a file while walking.
	// If not defined, then it always returns true.
	MatchFile func(path string) (bool, error)

	AbortIfDestParentDirNotExists bool

	// Parallelism controls how many file/symlink copies run concurrently.
	// Values <= 1 keep the previous serial behavior. Directory creation and match
	// callbacks always run on the walker goroutine regardless of this value.
	Parallelism int
}

type CopyRecurse struct {
	src  string
	dest string
	uid  *uint32
	gid  *uint32

	matchDir  func(path string) (DirAction, error)
	matchFile func(path string) (bool, error)

	abortIfDestParentDirNotExists bool

	// TODO: how memory/CPU-effective is working with this?
	visitedDestDirs []string

	processUmask os.FileMode
	processUID   int
	processGID   int

	parallelism int
	workCh      chan copyJob
	workCtx     context.Context
	workCancel  context.CancelFunc
	workWG      sync.WaitGroup
	errMu       sync.Mutex
	firstErr    error
}

type copyJobKind int

const (
	copyJobFile copyJobKind = iota
	copyJobSymlink
)

type copyJob struct {
	kind        copyJobKind
	src         string
	dest        string
	srcFileInfo os.FileInfo
}
