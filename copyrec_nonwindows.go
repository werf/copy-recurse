//go:build !windows
// +build !windows

package copyrec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/werf/logboek"
)

// maxFollowedSymlinks is how many symlinks are followed on the way to a directory, as in Linux.
const maxFollowedSymlinks = 40

func New(src, dest string, opts Options) (*CopyRecurse, error) {
	copyRec := &CopyRecurse{
		uid:                           opts.UID,
		gid:                           opts.GID,
		abortIfDestParentDirNotExists: opts.AbortIfDestParentDirNotExists,
		parallelism:                   opts.Parallelism,
	}

	if copyRec.parallelism < 1 {
		copyRec.parallelism = 1
	}

	// Cached once so per-file copy can decide whether an explicit fchmod/fchown
	// is required after O_CREAT. Umask read is racy against other goroutines
	// touching umask, but copy-recurse is the sole consumer in werf and callers
	// do not race with New().
	u := syscall.Umask(0)
	syscall.Umask(u)
	copyRec.processUmask = os.FileMode(u)

	var err error
	copyRec.src, err = filepath.Abs(src)
	if err != nil {
		return nil, fmt.Errorf("error getting absolute path for src %q: %w", src, err)
	}

	copyRec.dest, err = filepath.Abs(dest)
	if err != nil {
		return nil, fmt.Errorf("error getting absolute path for dest %q: %w", dest, err)
	}

	if opts.DestRoot != "" {
		copyRec.destRoot, err = filepath.Abs(opts.DestRoot)
		if err != nil {
			return nil, fmt.Errorf("error getting absolute path for dest root %q: %w", opts.DestRoot, err)
		}

		if rel, err := filepath.Rel(copyRec.destRoot, copyRec.dest); err != nil || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("dest %q is not inside dest root %q", copyRec.dest, copyRec.destRoot)
		}
	} else if srcFileInfo, err := os.Lstat(copyRec.src); err == nil && srcFileInfo.IsDir() {
		// Only a directory is copied into what a dest symlink points to. A file or a symlink
		// replaces dest itself: following the symlink would make the copy remove the directory
		// it points to, wherever that is. With a dest root, the dest symlink is resolved inside
		// of it once the directory is copied.
		copyRec.dest, err = dereferenceDestIfDir(copyRec.dest)
		if err != nil {
			return nil, fmt.Errorf("error dereferencing dest if directory: %w", err)
		}
	}

	switch {
	case opts.MatchDir == nil && opts.MatchFile == nil:
		copyRec.matchDir = func(path string) (DirAction, error) {
			return DirMatch, nil
		}
		copyRec.matchFile = func(path string) (bool, error) {
			return true, nil
		}
	case opts.MatchDir == nil:
		copyRec.matchDir = func(path string) (DirAction, error) {
			return DirFallThrough, nil
		}
		copyRec.matchFile = opts.MatchFile
	case opts.MatchFile == nil:
		copyRec.matchDir = opts.MatchDir
		copyRec.matchFile = func(path string) (bool, error) {
			return true, nil
		}
	default:
		copyRec.matchDir = opts.MatchDir
		copyRec.matchFile = opts.MatchFile
	}

	return copyRec, nil
}

func (c *CopyRecurse) Run(ctx context.Context) error {
	// What is known about the destination is from this run only, and so is the error of the workers.
	c.visitedDestDirs = nil
	c.firstErr = nil
	if c.destRoot != "" {
		destRootFS, err := os.OpenRoot(c.destRoot)
		if err != nil {
			return fmt.Errorf("error opening dest root: %w", err)
		}
		defer destRootFS.Close()
		c.destRootFS = destRootFS
		c.followedDestDirs = map[string]string{}
	}

	if err := c.prepareDestParentDir(ctx); err != nil {
		return fmt.Errorf("error creating destination directory: %w", err)
	}

	c.startWorkers(ctx)

	walkErr := walkPath(ctx, c.src, func(relEntryPath string, dirEntry *fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("error walking path: %w", err)
		}

		if e := c.workError(); e != nil {
			return e
		}

		entrySrc := filepath.Join(c.src, relEntryPath)
		entryDest := filepath.Join(c.dest, relEntryPath)

		logboek.Context(ctx).Debug().LogF("Walking path %q.\n", entrySrc)

		if (*dirEntry).IsDir() {
			if err := c.processDir(ctx, entrySrc, entryDest); errors.Is(err, fs.SkipDir) {
				return fs.SkipDir
			} else if err != nil {
				return fmt.Errorf("error processing directory: %w", err)
			}
		} else {
			if err := c.processFile(ctx, entrySrc, entryDest); err != nil {
				return fmt.Errorf("error processing file: %w", err)
			}
		}

		return nil
	})

	workErr := c.stopWorkers()

	if walkErr != nil {
		return fmt.Errorf("error walking path: %w", walkErr)
	}
	return workErr
}

func (c *CopyRecurse) startWorkers(ctx context.Context) {
	if c.parallelism <= 1 {
		return
	}
	c.workCtx, c.workCancel = context.WithCancel(ctx)
	c.workCh = make(chan copyJob, c.parallelism*4)
	for i := 0; i < c.parallelism; i++ {
		c.workWG.Add(1)
		go c.workerLoop()
	}
}

func (c *CopyRecurse) stopWorkers() error {
	if c.workCh == nil {
		return nil
	}
	close(c.workCh)
	c.workWG.Wait()
	c.workCancel()
	c.workCh = nil
	return c.firstErr
}

func (c *CopyRecurse) workerLoop() {
	defer c.workWG.Done()
	for job := range c.workCh {
		if c.workError() != nil {
			continue
		}
		if err := c.runJob(c.workCtx, job); err != nil {
			c.recordErr(err)
		}
	}
}

func (c *CopyRecurse) runJob(ctx context.Context, job copyJob) error {
	switch job.kind {
	case copyJobFile:
		return c.copyFile(ctx, job.src, job.srcFileInfo, statOf(job.srcFileInfo), job.dest)
	case copyJobSymlink:
		return c.copySymlink(ctx, job.src, job.dest)
	default:
		return fmt.Errorf("unexpected copy job kind %d", job.kind)
	}
}

func (c *CopyRecurse) recordErr(err error) {
	c.errMu.Lock()
	if c.firstErr == nil {
		c.firstErr = err
		if c.workCancel != nil {
			c.workCancel()
		}
	}
	c.errMu.Unlock()
}

func (c *CopyRecurse) workError() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.firstErr
}

// enqueueOrRun copies a file or a symlink right away, or hands the copy over to the workers.
func (c *CopyRecurse) enqueueOrRun(ctx context.Context, job copyJob) error {
	job.dest = c.followedDestPath(job.dest)

	if c.workCh == nil {
		return c.runJob(ctx, job)
	}
	if e := c.workError(); e != nil {
		return e
	}

	select {
	case <-c.workCtx.Done():
		if e := c.workError(); e != nil {
			return e
		}
		return c.workCtx.Err()
	case c.workCh <- job:
		return nil
	}
}

func statOf(fi os.FileInfo) *syscall.Stat_t {
	if fi == nil {
		return nil
	}
	st, _ := fi.Sys().(*syscall.Stat_t)
	return st
}

func (c *CopyRecurse) prepareDestParentDir(ctx context.Context) error {
	logboek.Context(ctx).Debug().LogF("Preparing parent dir for destination %q.\n", c.dest)

	if c.dest == c.destRoot {
		return nil
	}

	destParentDir := getParentDir(c.dest)
	if fileInfo, err := c.destLstat(destParentDir); errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		if c.abortIfDestParentDirNotExists {
			return fmt.Errorf("directory %q does not exist", destParentDir)
		}

		logboek.Context(ctx).Debug().LogF("Creating destination parent dir (and its parents) at %q.\n", destParentDir)
		if err := c.destMkdirAll(destParentDir, os.ModePerm); err != nil {
			return fmt.Errorf("error creating directories up to parent destination directory %q: %w", destParentDir, err)
		}
	} else if err != nil {
		return fmt.Errorf("error getting file info about parent destination directory %q: %w", destParentDir, err)
	} else if !fileInfo.IsDir() && fileInfo.Mode()&os.ModeSymlink == 0 {
		if err := c.recreateParentDir(ctx, destParentDir); err != nil {
			return fmt.Errorf("error recreating parent dir: %w", err)
		}
	} else if fileInfo.Mode()&os.ModeSymlink != 0 {
		if dereferencedDestParentDir, err := c.destStat(destParentDir); errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			if err := c.recreateParentDir(ctx, destParentDir); err != nil {
				return fmt.Errorf("error recreating parent dir: %w", err)
			}
		} else if err != nil {
			return fmt.Errorf("error getting dereferenced file info for destination parent dir %q: %w", destParentDir, err)
		} else if !dereferencedDestParentDir.IsDir() {
			if err := c.recreateParentDir(ctx, destParentDir); err != nil {
				return fmt.Errorf("error recreating parent dir: %w", err)
			}
		}
	}

	return nil
}

func (c *CopyRecurse) recreateParentDir(ctx context.Context, destParentDir string) error {
	if c.abortIfDestParentDirNotExists {
		return fmt.Errorf("something is in place of a destination parent dir %q", destParentDir)
	}

	logboek.Context(ctx).Debug().LogF("Removing file in place of a destination parent dir %q.\n", destParentDir)
	if err := c.destRemoveAll(destParentDir); err != nil {
		return fmt.Errorf("error removing file in place of a destination parent dir %q: %w", destParentDir, err)
	}

	logboek.Context(ctx).Debug().LogF("Creating destination parent dir (and its parents) at %q.\n", destParentDir)
	if err := c.destMkdirAll(destParentDir, os.ModePerm); err != nil {
		return fmt.Errorf("error creating directories up to parent destination directory %q: %w", destParentDir, err)
	}

	return nil
}

func (c *CopyRecurse) processFile(ctx context.Context, src, dest string) error {
	logboek.Context(ctx).Debug().LogF("Processing file %q.\n", src)

	if match, err := c.matchFile(src); err != nil {
		return fmt.Errorf("error matching file %q: %w", src, err)
	} else if match {
		if err := c.copyRecurse(ctx, src, dest); err != nil {
			return fmt.Errorf("error copying file: %w", err)
		}
		return nil
	} else {
		logboek.Context(ctx).Debug().LogF("Skipping file %q.\n", src)
		return nil
	}
}

func (c *CopyRecurse) processDir(ctx context.Context, src, dest string) error {
	logboek.Context(ctx).Debug().LogF("Processing directory %q.\n", src)

	if filepath.Clean(src) == c.src {
		logboek.Context(ctx).Debug().LogF("Will look for matches in directory %q.\n", src)
		return nil
	}

	action, err := c.matchDir(src)
	if err != nil {
		return fmt.Errorf("error matching directory %q: %w", src, err)
	}

	switch action {
	case DirMatch:
		logboek.Context(ctx).Debug().LogF("Dir %q fully matched.\n", src)
		if err := c.copyRecurse(ctx, src, dest); err != nil {
			return fmt.Errorf("error copying directory: %w", err)
		}
		return fs.SkipDir
	case DirFallThrough:
		logboek.Context(ctx).Debug().LogF("Will look for matches in directory %q.\n", src)
		return nil
	case DirMatchFallThrough:
		logboek.Context(ctx).Debug().LogF("Dir %q matched, will look for matches in it.\n", src)
		if err := c.createEmptyDirsChain(ctx, dest); err != nil {
			return fmt.Errorf("error creating empty dirs chain: %w", err)
		}
		return nil
	case DirSkip:
		logboek.Context(ctx).Debug().LogF("Skipping directory %q.\n", src)
		return fs.SkipDir
	default:
		panic(fmt.Sprintf("unexpected action (int %d)", action))
	}
}

func (c *CopyRecurse) copyRecurse(ctx context.Context, src, dest string) error {
	logboek.Context(ctx).Debug().LogF("Going to recursively copy %q to %q with UID/GID %v/%v.\n", src, dest, uint32PtrPString(c.uid), uint32PtrPString(c.gid))

	srcFileInfo, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("error getting stat for path %q: %w", src, err)
	}

	switch {
	case srcFileInfo.IsDir():
		if err := walkPath(ctx, src, func(entryRelPath string, dirEntry *fs.DirEntry, e error) error {
			if e != nil {
				return fmt.Errorf("error walking path: %w", e)
			}

			if werr := c.workError(); werr != nil {
				return werr
			}

			absEntrySrcPath := filepath.Join(src, entryRelPath)
			absEntryDestPath := filepath.Join(dest, entryRelPath)

			logboek.Context(ctx).Debug().LogF("Walking path %q for copying.\n", absEntrySrcPath)

			srcEntryFileInfo, err := (*dirEntry).Info()
			if err != nil {
				return fmt.Errorf("error getting file info for entry %q: %w", absEntryDestPath, err)
			}

			switch {
			case srcEntryFileInfo.IsDir():
				if err := c.createEmptyDirsChain(ctx, absEntryDestPath); err != nil {
					return fmt.Errorf("error creating empty dirs chain: %w", err)
				}
			case srcEntryFileInfo.Mode().IsRegular():
				if err := c.createEmptyDirsChain(ctx, getParentDir(absEntryDestPath)); err != nil {
					return fmt.Errorf("error creating empty dirs chain: %w", err)
				}

				if err := c.enqueueOrRun(ctx, copyJob{kind: copyJobFile, src: absEntrySrcPath, dest: absEntryDestPath, srcFileInfo: srcEntryFileInfo}); err != nil {
					return fmt.Errorf("error copying file: %w", err)
				}
			case srcEntryFileInfo.Mode()&os.ModeSymlink != 0:
				if err := c.createEmptyDirsChain(ctx, getParentDir(absEntryDestPath)); err != nil {
					return fmt.Errorf("error creating empty dirs chain: %w", err)
				}

				if err := c.enqueueOrRun(ctx, copyJob{kind: copyJobSymlink, src: absEntrySrcPath, dest: absEntryDestPath}); err != nil {
					return fmt.Errorf("error copying symlink: %w", err)
				}
			default:
				logboek.Context(ctx).Warn().LogF("File %q is of a type %q. Copying of such a type is not supported, skipping.\n", absEntrySrcPath, srcEntryFileInfo.Mode().Type().String())
			}

			return nil
		}); err != nil {
			return fmt.Errorf("error walking path: %w", err)
		}
	case srcFileInfo.Mode().IsRegular():
		if dest != c.dest {
			if err := c.createEmptyDirsChain(ctx, getParentDir(dest)); err != nil {
				return fmt.Errorf("error creating empty dirs chain: %w", err)
			}
		}

		if err := c.enqueueOrRun(ctx, copyJob{kind: copyJobFile, src: src, dest: dest, srcFileInfo: srcFileInfo}); err != nil {
			return fmt.Errorf("error copying file: %w", err)
		}
	case srcFileInfo.Mode()&os.ModeSymlink != 0:
		if dest != c.dest {
			if err := c.createEmptyDirsChain(ctx, getParentDir(dest)); err != nil {
				return fmt.Errorf("error creating empty dirs chain: %w", err)
			}
		}

		if err := c.enqueueOrRun(ctx, copyJob{kind: copyJobSymlink, src: src, dest: dest}); err != nil {
			return fmt.Errorf("error copying symlink: %w", err)
		}
	default:
		logboek.Context(ctx).Warn().LogF("File %q is of a type %q. Copying of such a type is not supported, skipping.\n", src, srcFileInfo.Mode().Type().String())
	}

	return nil
}

func (c *CopyRecurse) createEmptyDirsChain(ctx context.Context, destPath string) error {
	logboek.Context(ctx).Debug().LogF("Going to create empty dirs chain (if needed) for path %q.\n", destPath)

	// With a symlink kept, a path can be removed through another path that leads to it, including a
	// directory that is visited and a symlink that is followed. Then the directories are checked again.
	if c.destRemoved.Swap(false) && len(c.followedDestDirs) > 0 {
		c.visitedDestDirs = nil
		clear(c.followedDestDirs)
	}

	for _, visitedDir := range c.visitedDestDirs {
		if visitedDir == destPath {
			return nil
		}
	}

	dirsToVisit := []string{c.dest}

	if strings.HasPrefix(destPath, c.dest) && strings.TrimPrefix(filepath.Clean(destPath), c.dest) != "" {
		relDestPath, err := filepath.Rel(c.dest, destPath)
		if err != nil {
			return fmt.Errorf("error calculating relative path for base %q and target %q: %w", c.dest, destPath, err)
		}

		relDestPathParts := strings.Split(relDestPath, string(filepath.Separator))
		for i := 0; i < len(relDestPathParts); i++ {
			dirsToVisit = append([]string{filepath.Join(c.dest, filepath.Join(relDestPathParts[:i+1]...))}, dirsToVisit...)
		}
	}

	for _, visitedDir := range c.visitedDestDirs {
		if len(dirsToVisit) == 0 {
			return nil
		}

		for i, dirToVisit := range dirsToVisit {
			if dirToVisit == visitedDir {
				if i == 0 {
					return nil
				}
				dirsToVisit = dirsToVisit[:i+1]
				break
			}
		}
	}

	// Parents first: a dir is checked once the directory it is in is in place.
	slices.Reverse(dirsToVisit)

	for _, dir := range dirsToVisit {
		if err := c.createEmptyDirInChain(ctx, dir); err != nil {
			return fmt.Errorf("error creating empty dir %q: %w", destPath, err)
		}

		// A directory replaced on the way can be one that a directory visited before leads through.
		if c.destRemoved.Load() && len(c.followedDestDirs) > 0 {
			return c.createEmptyDirsChain(ctx, destPath)
		}
	}

	c.visitedDestDirs = append(c.visitedDestDirs, dirsToVisit...)

	return nil
}

func (c *CopyRecurse) createEmptyDirInChain(ctx context.Context, destPath string) error {
	logboek.Context(ctx).Debug().LogF("Going to create empty dir (if needed) %q.\n", destPath)

	relEntryPath, err := filepath.Rel(c.dest, destPath)
	if err != nil {
		return fmt.Errorf("error calculating relative source path from base %q and target %q: %w", c.dest, destPath, err)
	}

	srcPath := filepath.Join(c.src, relEntryPath)

	srcFileInfo, err := os.Lstat(srcPath)
	if err != nil {
		return fmt.Errorf("error getting file info for %q: %w", relEntryPath, err)
	}

	var srcStat *syscall.Stat_t
	if c.uid == nil || c.gid == nil {
		srcStat = srcFileInfo.Sys().(*syscall.Stat_t)
	}

	perm := srcFileInfo.Mode().Perm()

	var existingStat *syscall.Stat_t

	// ownerPath is what is in place of the directory, with the kept symlinks on the way to it followed.
	ownerPath := c.followedDestPath(destPath)
	ownerFileInfo, err := c.destLstat(ownerPath)

	// With a dest root, a symlink that leads to a directory is kept. The directory gets the permissions
	// of the source directory, and the symlink gets its ownership.
	dirPath, dirFileInfo := ownerPath, ownerFileInfo
	if err == nil && c.destRootFS != nil && ownerFileInfo.Mode()&os.ModeSymlink != 0 {
		// The symlinks are counted on the whole path to the directory, from the dest root.
		followedPath, followedFileInfo, err := c.followDestSymlink(destPath)
		if err != nil {
			return fmt.Errorf("error following symlink %q: %w", ownerPath, err)
		} else if followedFileInfo != nil {
			c.followedDestDirs[destPath] = followedPath
			dirPath, dirFileInfo = followedPath, followedFileInfo
		}
	}

	if errors.Is(err, os.ErrNotExist) {
		logboek.Context(ctx).Debug().LogF("Creating dir %q with perms %s.\n", dirPath, perm)
		if err := c.destMkdir(dirPath, perm); err != nil {
			return fmt.Errorf("error creating directory %q: %w", dirPath, err)
		}
		if perm&c.processUmask != 0 {
			if err := c.destChmod(dirPath, perm); err != nil {
				return fmt.Errorf("error changing permissions for %q to %s: %w", dirPath, perm, err)
			}
		}
	} else if err != nil {
		return fmt.Errorf("can't get file info for %q: %w", dirPath, err)
	} else if !dirFileInfo.IsDir() {
		logboek.Context(ctx).Debug().LogF("Removing path %q.\n", dirPath)
		if err := c.destRemoveAll(dirPath); err != nil {
			return fmt.Errorf("error removing path %q: %w", dirPath, err)
		}

		logboek.Context(ctx).Debug().LogF("Creating dir %q with perms %s.\n", dirPath, perm)
		if err := c.destMkdir(dirPath, perm); err != nil {
			return fmt.Errorf("error creating directory %q: %w", dirPath, err)
		}
		if perm&c.processUmask != 0 {
			if err := c.destChmod(dirPath, perm); err != nil {
				return fmt.Errorf("error changing permissions for %q to %s: %w", dirPath, perm, err)
			}
		}
	} else {
		existingStat, _ = ownerFileInfo.Sys().(*syscall.Stat_t)
		if dirFileInfo.Mode().Perm() != perm {
			logboek.Context(ctx).Debug().LogF("Setting perms of already present dir %q to %s.\n", dirPath, perm)
			if err := c.destChmod(dirPath, perm); err != nil {
				return fmt.Errorf("error changing permissions for %q to %s: %w", dirPath, perm, err)
			}
		}
	}

	// A created directory can get the group of the directory it is in, for one with the setgid bit.
	if existingStat == nil {
		fileInfo, err := c.destLstat(ownerPath)
		if err != nil {
			return fmt.Errorf("error getting file info for %q: %w", ownerPath, err)
		}
		existingStat = statOf(fileInfo)
	}

	if err := c.processDirOwnership(ctx, ownerPath, srcStat, existingStat); err != nil {
		return fmt.Errorf("error processing dir ownership: %w", err)
	}

	return nil
}

func (c *CopyRecurse) copyFile(ctx context.Context, src string, srcFileInfo os.FileInfo, srcStat *syscall.Stat_t, dest string) error {
	logboek.Context(ctx).Debug().LogF("Going to copy file %q to %q with UID/GID %v/%v.\n", src, dest, uint32PtrPString(c.uid), uint32PtrPString(c.gid))

	logboek.Context(ctx).Debug().LogF("Opening source file %q.\n", src)
	srcFile, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("error opening file %q: %w", src, err)
	}
	defer srcFile.Close()

	var existingPerm os.FileMode
	destExisted := false

	if fi, err := c.destLstat(dest); err == nil {
		if !fi.Mode().IsRegular() {
			logboek.Context(ctx).Debug().LogF("Removing non-regular path %q.\n", dest)
			if err := c.destRemoveAll(dest); err != nil {
				return fmt.Errorf("error removing path %q: %w", dest, err)
			}
		} else {
			destExisted = true
			existingPerm = fi.Mode().Perm()
		}
	}

	perm := srcFileInfo.Mode().Perm()

	logboek.Context(ctx).Debug().LogF("Creating destination file %q with perms %s.\n", dest, perm)
	destFile, err := c.destOpenFile(dest, os.O_RDWR|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("error creating file %q: %w", dest, err)
	}
	defer destFile.Close()

	needChmod := false
	if destExisted {
		needChmod = existingPerm != perm
	} else {
		needChmod = perm&c.processUmask != 0
	}
	if needChmod {
		logboek.Context(ctx).Debug().LogF("Chmod destination file %q to %s.\n", dest, perm)
		if err := destFile.Chmod(perm); err != nil {
			return fmt.Errorf("error changing permissions for file %q to %s: %w", dest, perm, err)
		}
	}

	if err := c.processFileOwnership(ctx, srcStat, destFile); err != nil {
		return fmt.Errorf("error processing file ownership: %w", err)
	}

	logboek.Context(ctx).Debug().LogF("Copying file contents from %q to %q.\n", src, dest)
	if _, err := io.Copy(destFile, srcFile); err != nil {
		return fmt.Errorf("error copying file from %q to %q: %w", src, dest, err)
	}

	return nil
}

func (c *CopyRecurse) copySymlink(ctx context.Context, src string, dest string) error {
	logboek.Context(ctx).Debug().LogF("Going to copy symlink %q to %q as is with UID/GID %v/%v.\n", src, dest, uint32PtrPString(c.uid), uint32PtrPString(c.gid))

	linkDestination, err := os.Readlink(src)
	if err != nil {
		return fmt.Errorf("error reading symlink %q: %w", src, err)
	}

	logboek.Context(ctx).Debug().LogF("Removing path %q.\n", dest)
	if err := c.destRemoveAll(dest); err != nil {
		return fmt.Errorf("error removing path %q: %w", dest, err)
	}

	logboek.Context(ctx).Debug().LogF("Creating symlink from %q to %q.\n", dest, linkDestination)
	if err := c.destSymlink(linkDestination, dest); err != nil {
		return fmt.Errorf("error creating symlink %q: %w", dest, err)
	}

	return nil
}

func (c *CopyRecurse) processFileOwnership(ctx context.Context, srcStat *syscall.Stat_t, destFile *os.File) error {
	logboek.Context(ctx).Debug().LogF("Processing file %q ownership.\n", destFile.Name())

	// A created file can get the group of the directory it is in, for one with the setgid bit.
	fileInfo, err := destFile.Stat()
	if err != nil {
		return fmt.Errorf("error getting file info for %q: %w", destFile.Name(), err)
	}

	targetUID, targetGID := getNewUIDAndGID(c.uid, c.gid, srcStat)
	if stat := statOf(fileInfo); targetUID == int(stat.Uid) && targetGID == int(stat.Gid) {
		return nil
	}

	logboek.Context(ctx).Debug().LogF("Changing file %q ownership to %d/%d.\n", destFile.Name(), targetUID, targetGID)
	if err := destFile.Chown(targetUID, targetGID); err != nil {
		return fmt.Errorf("error changing ownership for %q: %w", destFile.Name(), err)
	}

	return nil
}

func (c *CopyRecurse) processDirOwnership(ctx context.Context, path string, srcStat, existingStat *syscall.Stat_t) error {
	logboek.Context(ctx).Debug().LogF("Processing dir %q ownership.\n", path)

	targetUID, targetGID := getNewUIDAndGID(c.uid, c.gid, srcStat)
	if targetUID == int(existingStat.Uid) && targetGID == int(existingStat.Gid) {
		return nil
	}

	logboek.Context(ctx).Debug().LogF("Changing dir %q ownership to %d/%d.\n", path, targetUID, targetGID)
	if err := c.destLchown(path, targetUID, targetGID); err != nil {
		return fmt.Errorf("error changing ownership for %q: %w", path, err)
	}

	return nil
}

// followedDestPath returns where the destination path is located once the kept symlinks on the way to
// it are followed.
func (c *CopyRecurse) followedDestPath(path string) string {
	for dir := path; len(c.followedDestDirs) > 0 && len(dir) > len(c.dest); {
		dir = filepath.Dir(dir)
		if followedDir, ok := c.followedDestDirs[dir]; ok {
			return filepath.Join(followedDir, path[len(dir):])
		}
	}

	return path
}

// followDestSymlink returns the directory that the destination path leads to and its file info, or no
// file info when the path leads to no directory. The symlinks on the path are followed inside the dest
// root, the way a process with the dest root as its root directory follows them.
func (c *CopyRecurse) followDestSymlink(path string) (string, os.FileInfo, error) {
	// From here on the entries are copied one by one, in the order they are walked, after the copies
	// started so far. An entry copied through a symlink can land on a path that another entry is
	// copied to, and can change where a symlink leads.
	if err := c.stopWorkers(); err != nil {
		return "", nil, err
	}

	// dirParts is the path to a directory in the dest root with no symlink on the way, and pathParts
	// is what is left to follow from that directory.
	var dirParts []string
	pathParts := strings.Split(c.destRootRel(path), string(filepath.Separator))

	for followedSymlinks := 0; len(pathParts) > 0; {
		part := pathParts[0]
		pathParts = pathParts[1:]

		switch part {
		case "", ".":
			continue
		case "..":
			if len(dirParts) > 0 {
				dirParts = dirParts[:len(dirParts)-1]
			}
			continue
		}

		partPath := filepath.Join(filepath.Join(dirParts...), part)
		fileInfo, err := c.destRootFS.Lstat(partPath)
		switch {
		case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENAMETOOLONG):
			// A name too long for a file is not there either.
			return "", nil, nil
		case err != nil:
			return "", nil, fmt.Errorf("error getting file info for %q: %w", partPath, err)
		case fileInfo.Mode()&os.ModeSymlink != 0:
			if followedSymlinks++; followedSymlinks > maxFollowedSymlinks {
				return "", nil, nil
			}

			target, err := c.destRootFS.Readlink(partPath)
			if err != nil {
				return "", nil, fmt.Errorf("error reading symlink %q: %w", partPath, err)
			}

			if filepath.IsAbs(target) {
				dirParts = nil
			}
			pathParts = append(strings.Split(target, string(filepath.Separator)), pathParts...)
		case !fileInfo.IsDir():
			return "", nil, nil
		default:
			dirParts = append(dirParts, part)
		}
	}

	dirPath := filepath.Join(c.destRoot, filepath.Join(dirParts...))
	dirFileInfo, err := c.destLstat(dirPath)
	if err != nil {
		return "", nil, fmt.Errorf("error getting file info for %q: %w", dirPath, err)
	}

	return dirPath, dirFileInfo, nil
}

// destRootRel returns the destination path relative to the dest root. A path outside the dest root is
// refused by destRootFS.
func (c *CopyRecurse) destRootRel(path string) string {
	rel, _ := filepath.Rel(c.destRoot, path) // Both are absolute.
	return rel
}

// The functions below run an operation on a destination path: inside the dest root when there is one,
// so that no symlink on the way leads out of it. There, every operation walks the path from the dest
// root, one directory at a time.

func (c *CopyRecurse) destLstat(path string) (os.FileInfo, error) {
	if c.destRootFS == nil {
		return os.Lstat(path)
	}
	return c.destRootFS.Lstat(c.destRootRel(path))
}

func (c *CopyRecurse) destStat(path string) (os.FileInfo, error) {
	if c.destRootFS == nil {
		return os.Stat(path)
	}
	return c.destRootFS.Stat(c.destRootRel(path))
}

func (c *CopyRecurse) destMkdir(path string, perm os.FileMode) error {
	if c.destRootFS == nil {
		return os.Mkdir(path, perm)
	}
	return c.destRootFS.Mkdir(c.destRootRel(path), perm)
}

func (c *CopyRecurse) destMkdirAll(path string, perm os.FileMode) error {
	if c.destRootFS == nil {
		return os.MkdirAll(path, perm)
	}
	return c.destRootFS.MkdirAll(c.destRootRel(path), perm)
}

func (c *CopyRecurse) destChmod(path string, perm os.FileMode) error {
	if c.destRootFS == nil {
		return os.Chmod(path, perm)
	}
	return c.destRootFS.Chmod(c.destRootRel(path), perm)
}

func (c *CopyRecurse) destLchown(path string, uid, gid int) error {
	if c.destRootFS == nil {
		return os.Lchown(path, uid, gid)
	}
	return c.destRootFS.Lchown(c.destRootRel(path), uid, gid)
}

func (c *CopyRecurse) destRemoveAll(path string) error {
	if c.destRootFS == nil {
		return os.RemoveAll(path)
	}
	// Only what replaces something removed can change the directory that a dest path leads to.
	c.destRemoved.Store(true)
	return c.destRootFS.RemoveAll(c.destRootRel(path))
}

func (c *CopyRecurse) destOpenFile(path string, flag int, perm os.FileMode) (*os.File, error) {
	if c.destRootFS == nil {
		return os.OpenFile(path, flag, perm)
	}
	return c.destRootFS.OpenFile(c.destRootRel(path), flag, perm)
}

func (c *CopyRecurse) destSymlink(target, path string) error {
	if c.destRootFS == nil {
		return os.Symlink(target, path)
	}
	return c.destRootFS.Symlink(target, c.destRootRel(path))
}

func walkPath(ctx context.Context, path string, fn func(entryRelPath string, dirEntry *fs.DirEntry, err error) error) error {
	fileInfo, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("error getting file info for path %q: %w", path, err)
	}

	if !fileInfo.IsDir() {
		entry := fs.FileInfoToDirEntry(fileInfo)
		logboek.Context(ctx).Debug().LogF("Executing walk function for file entry %q.\n", entry.Name())
		return fn(".", &entry, nil)
	} else {
		rootFs := os.DirFS(path)
		if err := fs.WalkDir(rootFs, ".", func(relSrc string, entry fs.DirEntry, err error) error {
			logboek.Context(ctx).Debug().LogF("Executing walk function for dir entry %q.\n", entry.Name())
			return fn(relSrc, &entry, err)
		}); err != nil {
			return fmt.Errorf("error walking directory %q: %w", rootFs, err)
		}
		return nil
	}
}

func getParentDir(path string) string {
	return filepath.Dir(filepath.Clean(path))
}

func getNewUIDAndGID(newDestUid, newDestGid *uint32, srcStat *syscall.Stat_t) (int, int) {
	var uid int
	if newDestUid != nil {
		uid = int(*newDestUid)
	} else {
		uid = int(srcStat.Uid)
	}

	var gid int
	if newDestGid != nil {
		gid = int(*newDestGid)
	} else {
		gid = int(srcStat.Gid)
	}

	return uid, gid
}

func uint32PtrPString(num *uint32) string {
	if num == nil {
		return "NIL"
	}

	return fmt.Sprintf("%d", *num)
}

func dereferenceDestIfDir(dest string) (string, error) {
	newDest := dest

	destFileInfo, err := os.Lstat(dest)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return newDest, nil
	} else if err != nil {
		return "", fmt.Errorf("error getting file info for file %q: %w", dest, err)
	}

	if destFileInfo.Mode()&os.ModeSymlink != 0 {
		if dereferencedFileInfo, err := os.Stat(dest); errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return newDest, nil
		} else if err != nil {
			return "", fmt.Errorf("error getting dereferencing file info for %q: %w", dest, err)
		} else if dereferencedFileInfo.IsDir() {
			newDest, err = filepath.EvalSymlinks(dest)
			if err != nil {
				return "", fmt.Errorf("error resolving symlink at %q: %w", dest, err)
			}
		}
	}

	return newDest, nil
}
