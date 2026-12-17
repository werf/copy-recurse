package copyrec

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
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

	// DestRoot is the root of the filesystem dest is in, such as the root of a container mounted on the
	// host. dest has to be DestRoot or a path inside it. With DestRoot set:
	//
	//   - A destination symlink in place of a copied directory is kept when it leads to a directory, and
	//     the entries are copied into that directory. The symlink is followed inside DestRoot, the way a
	//     process with DestRoot as its root directory follows it: an absolute target starts at DestRoot,
	//     ".." in DestRoot leads to DestRoot, and every path element on the way has to be a directory or
	//     lead to one. As with "rsync --keep-dirlinks", the directory gets the permissions of the source
	//     directory, and the symlink gets its ownership. A symlink that leads to no directory is replaced
	//     with a directory. Without DestRoot such a symlink is replaced when it is below dest, and
	//     resolved on the host when it is dest.
	//   - From the first destination symlink in place of a copied directory on, the entries are copied
	//     one by one, in the order they are walked, whatever Parallelism is: an entry copied through a
	//     symlink can land on a path that another entry is copied to, and can change where a symlink
	//     leads. A symlink is followed as it is by the time its directory is copied.
	//   - Destination paths are accessed inside DestRoot, with os.Root: nothing is created, changed or
	//     removed outside of it. A symlink on the way to the parent directory of dest is followed as
	//     os.Root follows it: the copy fails when the symlink is absolute or leads above DestRoot.
	DestRoot string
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

	destRoot string
	// destRootFS runs the destination operations inside destRoot. It is nil without destRoot.
	destRootFS *os.Root
	// followedDestDirs maps a destination directory that is a kept symlink to the directory it leads to.
	followedDestDirs map[string]string
	// destRemoved is set once something is removed from the destination.
	destRemoved atomic.Bool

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
