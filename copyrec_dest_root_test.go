package copyrec_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	copyrec "github.com/werf/copy-recurse"
)

var _ = Describe("CopyRecurse with a dest root", func() {
	// destRoot is two directories below tmpRoot. hostDir and hostUsrBin are outside of it, where a
	// symlink of the dest root would lead when resolved on the host: nothing may be written there.
	var tmpSrc, destRoot, hostDir, hostUsrBin string
	var ctx context.Context

	// inDestRoot returns a path in the dest root. HOST stands for hostDir, as a symlink target or as the
	// directory with the same path inside the dest root.
	inDestRoot := func(path string) string {
		return filepath.Join(destRoot, strings.ReplaceAll(path, "HOST", hostDir))
	}

	symlinkInDestRoot := func(links map[string]string) {
		for link, target := range links {
			Expect(os.Symlink(strings.ReplaceAll(target, "HOST", hostDir), inDestRoot(link))).To(Succeed())
		}
	}

	copyToDestRoot := func(opts copyrec.Options) error {
		opts.DestRoot = destRoot
		copyRec, err := copyrec.New(tmpSrc, destRoot, opts)
		Expect(err).ToNot(HaveOccurred())
		return copyRec.Run(ctx)
	}

	expectHostUntouched := func() {
		for _, dir := range []string{hostDir, hostUsrBin} {
			entries, err := os.ReadDir(dir)
			Expect(err).ToNot(HaveOccurred())
			Expect(entries).To(BeEmpty())
		}
	}

	// A file of this size is still being copied by a worker when the walk gets to the entries after it.
	writeBigFile := func(path string) {
		Expect(os.WriteFile(filepath.Join(tmpSrc, path), make([]byte, 16<<20), 0o644)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()

		tmpRoot, err := os.MkdirTemp("", "*-copyrec-test")
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(os.RemoveAll, tmpRoot)

		tmpSrc = filepath.Join(tmpRoot, "src")
		destRoot = filepath.Join(tmpRoot, "sysroot", "root")
		hostDir = filepath.Join(tmpRoot, "host")
		hostUsrBin = filepath.Join(tmpRoot, "usr", "bin")

		for _, dir := range []string{tmpSrc, hostDir, hostUsrBin, inDestRoot("usr/bin")} {
			Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
		}
		Expect(os.WriteFile(inDestRoot("usr/bin/keep"), []byte("keep"), 0o644)).To(Succeed())
	})

	Describe("copying a directory to a dest symlink", func() {
		BeforeEach(func() {
			Expect(os.Mkdir(filepath.Join(tmpSrc, "bin"), 0o750)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(tmpSrc, "bin", "tool"), []byte("copied"), 0o755)).To(Succeed())
		})

		DescribeTable("keeps a symlink that leads to a directory inside the dest root and copies into that directory",
			func(links map[string]string, wantDir string, opts copyrec.Options) {
				Expect(os.MkdirAll(inDestRoot("HOST"), 0o755)).To(Succeed())
				symlinkInDestRoot(links)

				Expect(copyToDestRoot(opts)).To(Succeed())

				Expect(os.Readlink(inDestRoot("bin"))).To(Equal(strings.ReplaceAll(links["bin"], "HOST", hostDir)))
				Expect(getFileContent(filepath.Join(inDestRoot(wantDir), "tool"))).To(Equal("copied"))
				// The directory takes the mode of the source directory, as a destination directory does.
				fi, _ := getFileInfoAndStat(inDestRoot(wantDir))
				Expect(fi.Mode().String()).To(Equal(os.FileMode(0o750 | os.ModeDir).String()))
				Expect(getFileContent(inDestRoot("usr/bin/keep"))).To(Equal("keep"))
				expectHostUntouched()
			},
			Entry("relative symlink", map[string]string{"bin": "usr/bin"}, "usr/bin", copyrec.Options{}),
			Entry("relative symlink, with copies run concurrently", map[string]string{"bin": "usr/bin"}, "usr/bin", copyrec.Options{Parallelism: 8}),
			Entry("relative symlink, with entries matched one by one", map[string]string{"bin": "usr/bin"}, "usr/bin", copyrec.Options{
				MatchFile: func(path string) (bool, error) { return true, nil },
			}),
			Entry("chain of symlinks", map[string]string{"bin": "sbin", "sbin": "usr/bin"}, "usr/bin", copyrec.Options{}),
			Entry(`symlink through ".." of a directory`, map[string]string{"bin": "usr/bin/../bin"}, "usr/bin", copyrec.Options{}),
			Entry(`symlink through ".." of a symlink to a directory`, map[string]string{"bin": "sbin/../bin", "sbin": "usr/bin"}, "usr/bin", copyrec.Options{}),
			Entry(`symlink through "." and ".."`, map[string]string{"bin": "usr/./../usr/bin"}, "usr/bin", copyrec.Options{}),
			Entry("symlink leading above the dest root", map[string]string{"bin": "../../usr/bin"}, "usr/bin", copyrec.Options{}),
			Entry(`symlink to ".." of the dest root`, map[string]string{"bin": ".."}, ".", copyrec.Options{}),
			Entry("absolute symlink", map[string]string{"bin": "HOST"}, "HOST", copyrec.Options{}),
			Entry("absolute symlink to the dest root", map[string]string{"bin": "/"}, ".", copyrec.Options{}),
			Entry("relative symlink to an absolute symlink", map[string]string{"bin": "opt", "opt": "HOST"}, "HOST", copyrec.Options{}),
		)

		DescribeTable("replaces a symlink that leads to no directory inside the dest root with a directory",
			func(links map[string]string) {
				symlinkInDestRoot(links)
				otherDirs := []string{".", "usr", "usr/bin"}
				otherDirModes := map[string]os.FileMode{}
				for _, dir := range otherDirs {
					fi, _ := getFileInfoAndStat(inDestRoot(dir))
					otherDirModes[dir] = fi.Mode()
				}

				Expect(copyToDestRoot(copyrec.Options{})).To(Succeed())

				fi, _ := getFileInfoAndStat(inDestRoot("bin"))
				Expect(fi.Mode().String()).To(Equal(os.FileMode(0o750 | os.ModeDir).String()))
				Expect(getFileContent(inDestRoot("bin/tool"))).To(Equal("copied"))

				// No other directory is copied into, or takes the mode of the source directory. The dest
				// root takes the mode of the source root, which is the same.
				for _, dir := range otherDirs {
					fi, _ := getFileInfoAndStat(inDestRoot(dir))
					Expect(fi.Mode()).To(Equal(otherDirModes[dir]), dir)
					Expect(filepath.Join(inDestRoot(dir), "tool")).ToNot(BeAnExistingFile())
				}
				Expect(getFileContent(inDestRoot("usr/bin/keep"))).To(Equal("keep"))
				expectHostUntouched()
			},
			Entry("symlink loop", map[string]string{"bin": "loop", "loop": "bin"}),
			Entry("dangling symlink", map[string]string{"bin": "missing"}),
			Entry("symlink to a file", map[string]string{"bin": "usr/bin/keep"}),
			Entry("symlink to a path below a file", map[string]string{"bin": "usr/bin/keep/sub"}),
			Entry(`symlink to a directory through ".." of a missing path`, map[string]string{"bin": "missing/../usr/bin"}),
			Entry(`symlink to a directory through ".." of a dangling symlink`, map[string]string{"bin": "sbin/../usr/bin", "sbin": "missing"}),
			Entry(`symlink to ".." of a file`, map[string]string{"bin": "usr/bin/keep/.."}),
			Entry(`symlink to ".." of a missing path`, map[string]string{"bin": "missing/.."}),
			Entry("symlink to a name that is too long for a file", map[string]string{"bin": strings.Repeat("a", 256)}),
			Entry("absolute symlink to a directory outside the dest root", map[string]string{"bin": "HOST"}),
		)

		It("resolves a dest that is a symlink inside the dest root", func() {
			Expect(os.MkdirAll(inDestRoot("HOST"), 0o755)).To(Succeed())
			symlinkInDestRoot(map[string]string{"bin": "HOST"})

			copyRec, err := copyrec.New(filepath.Join(tmpSrc, "bin"), inDestRoot("bin"), copyrec.Options{DestRoot: destRoot})
			Expect(err).ToNot(HaveOccurred())
			Expect(copyRec.Run(ctx)).To(Succeed())

			Expect(os.Readlink(inDestRoot("bin"))).To(Equal(hostDir))
			Expect(getFileContent(inDestRoot("HOST/tool"))).To(Equal("copied"))
			expectHostUntouched()
		})

		It("follows a symlink in the directory a kept symlink leads to", func() {
			Expect(os.Mkdir(filepath.Join(tmpSrc, "bin", "sub"), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(tmpSrc, "bin", "sub", "tool"), []byte("copied"), 0o755)).To(Succeed())
			Expect(os.Mkdir(inDestRoot("opt"), 0o755)).To(Succeed())
			symlinkInDestRoot(map[string]string{"bin": "usr/bin", "usr/bin/sub": "/opt"})

			Expect(copyToDestRoot(copyrec.Options{})).To(Succeed())

			Expect(os.Readlink(inDestRoot("usr/bin/sub"))).To(Equal("/opt"))
			Expect(getFileContent(inDestRoot("opt/tool"))).To(Equal("copied"))
			Expect(getFileContent(inDestRoot("usr/bin/tool"))).To(Equal("copied"))
		})

		It("replaces a symlink in place of a copied file in the directory a symlink leads to", func() {
			symlinkInDestRoot(map[string]string{"bin": "usr/bin", "usr/bin/tool": "HOST"})

			Expect(copyToDestRoot(copyrec.Options{})).To(Succeed())

			fi, _ := getFileInfoAndStat(inDestRoot("usr/bin/tool"))
			Expect(fi.Mode().IsRegular()).To(BeTrue())
			Expect(getFileContent(inDestRoot("usr/bin/tool"))).To(Equal("copied"))
			expectHostUntouched()
		})

		DescribeTable("gives the ownership of the source directory to a kept symlink, and not to the directory it leads to",
			func(dirInTheGroup bool) {
				gid := getOtherUserGroup()
				gidOf := func(path string) int {
					_, stat := getFileInfoAndStat(inDestRoot(path))
					return int(stat.Gid)
				}
				if dirInTheGroup {
					Expect(os.Lchown(inDestRoot("usr/bin"), -1, gid)).To(Succeed())
				}
				dirGID := gidOf("usr/bin")
				Expect(os.Mkdir(filepath.Join(tmpSrc, "lib"), 0o755)).To(Succeed())
				symlinkInDestRoot(map[string]string{"bin": "usr/bin", "lib": "missing"})
				Expect(gidOf("bin")).ToNot(Equal(gid))

				Expect(copyToDestRoot(copyrec.Options{GID: intToUint32Ptr(gid)})).To(Succeed())

				Expect(gidOf("bin")).To(Equal(gid))
				Expect(gidOf("usr/bin")).To(Equal(dirGID))
				Expect(gidOf("usr/bin/tool")).To(Equal(gid))
				// The directory that replaces a symlink is given the ownership, as a created directory is.
				Expect(gidOf("lib")).To(Equal(gid))
			},
			Entry("with the directory in another group", false),
			Entry("with the directory in the group of the source directory", true),
		)

		DescribeTable("gives the requested group to the entries created in a directory that gives them its group",
			func(withDestRoot bool) {
				// The setgid bit of usr/bin gives the entries created in it the group of usr/bin. The source
				// directory has the permission bits of usr/bin, so the copy leaves its mode as it is.
				gid := getOtherUserGroup()
				Expect(os.Lchown(inDestRoot("usr/bin"), -1, gid)).To(Succeed())
				Expect(os.Chmod(inDestRoot("usr/bin"), 0o750|os.ModeSetgid)).To(Succeed())
				Expect(os.Mkdir(filepath.Join(tmpSrc, "bin", "sub"), 0o750)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(tmpSrc, "bin", "sub", "file"), []byte("copied"), 0o644)).To(Succeed())
				opts := copyrec.Options{GID: intToUint32Ptr(os.Getegid())}

				if withDestRoot {
					symlinkInDestRoot(map[string]string{"bin": "usr/bin"})
					Expect(copyToDestRoot(opts)).To(Succeed())
				} else {
					for _, name := range []string{"tool", "sub"} {
						copyRec, err := copyrec.New(filepath.Join(tmpSrc, "bin", name), inDestRoot(filepath.Join("usr/bin", name)), opts)
						Expect(err).ToNot(HaveOccurred())
						Expect(copyRec.Run(ctx)).To(Succeed())
					}
				}

				fi, stat := getFileInfoAndStat(inDestRoot("usr/bin"))
				Expect(fi.Mode() & os.ModeSetgid).ToNot(BeZero())
				Expect(int(stat.Gid)).To(Equal(gid))
				for _, path := range []string{"usr/bin/tool", "usr/bin/sub", "usr/bin/sub/file"} {
					_, stat := getFileInfoAndStat(inDestRoot(path))
					Expect(int(stat.Gid)).To(Equal(os.Getegid()), path)
				}
			},
			Entry("through a kept symlink", true),
			Entry("without a dest root", false),
		)

		It("follows the symlinks as they are when it is run again", func() {
			symlinkInDestRoot(map[string]string{"bin": "usr/bin"})
			copyRec, err := copyrec.New(tmpSrc, destRoot, copyrec.Options{DestRoot: destRoot})
			Expect(err).ToNot(HaveOccurred())
			Expect(copyRec.Run(ctx)).To(Succeed())

			Expect(os.Remove(inDestRoot("bin"))).To(Succeed())
			Expect(os.Mkdir(inDestRoot("bin"), 0o750)).To(Succeed())
			Expect(copyRec.Run(ctx)).To(Succeed())

			Expect(getFileContent(inDestRoot("bin/tool"))).To(Equal("copied"))
		})

		It("replaces a symlink in place of a copied directory when it is run again, without a dest root", func() {
			copyRec, err := copyrec.New(tmpSrc, destRoot, copyrec.Options{})
			Expect(err).ToNot(HaveOccurred())
			Expect(copyRec.Run(ctx)).To(Succeed())

			Expect(os.RemoveAll(inDestRoot("bin"))).To(Succeed())
			symlinkInDestRoot(map[string]string{"bin": "HOST"})
			Expect(copyRec.Run(ctx)).To(Succeed())

			fi, _ := getFileInfoAndStat(inDestRoot("bin"))
			Expect(fi.IsDir()).To(BeTrue())
			Expect(getFileContent(inDestRoot("bin/tool"))).To(Equal("copied"))
			expectHostUntouched()
		})

		DescribeTable("follows a kept symlink again once a copied symlink changes where it leads",
			func(opts copyrec.Options) {
				// bin leads to current, which is the dest root until the symlink copied to bin/current
				// makes it v2: bin/tool, copied next, lands there.
				Expect(os.Symlink("v2", filepath.Join(tmpSrc, "bin", "current"))).To(Succeed())
				Expect(os.Mkdir(inDestRoot("v2"), 0o755)).To(Succeed())
				symlinkInDestRoot(map[string]string{"bin": "current", "current": "."})

				Expect(copyToDestRoot(opts)).To(Succeed())

				Expect(os.Readlink(inDestRoot("bin"))).To(Equal("current"))
				Expect(os.Readlink(inDestRoot("current"))).To(Equal("v2"))
				Expect(getFileContent(inDestRoot("v2/tool"))).To(Equal("copied"))
				Expect(inDestRoot("tool")).ToNot(BeAnExistingFile())
			},
			Entry("with one copy at a time", copyrec.Options{}),
			Entry("with copies run concurrently", copyrec.Options{Parallelism: 8}),
		)
	})

	DescribeTable("follows as many symlinks on the way to a directory as Linux does, 40",
		func(binLinks, subLinks int, wantFile string) {
			// bin leads to usr/bin through binLinks symlinks, and usr/bin/sub to usr/bin/real through subLinks.
			symlinkChain := func(dir, name string, links int, target string) {
				for i := range links {
					link, next := fmt.Sprint(name, i), fmt.Sprint(name, i+1)
					if i == 0 {
						link = name
					}
					if i == links-1 {
						next = target
					}
					symlinkInDestRoot(map[string]string{filepath.Join(dir, link): next})
				}
			}
			symlinkChain(".", "bin", binLinks, "usr/bin")
			Expect(os.Mkdir(inDestRoot("usr/bin/real"), 0o755)).To(Succeed())
			symlinkChain("usr/bin", "sub", subLinks, "real")
			Expect(os.MkdirAll(filepath.Join(tmpSrc, "bin", "sub"), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(tmpSrc, "bin", "sub", "file"), []byte("copied"), 0o644)).To(Succeed())

			Expect(copyToDestRoot(copyrec.Options{})).To(Succeed())

			// The file is in wantFile, on a path without symlinks.
			for dir := filepath.Dir(wantFile); dir != "."; dir = filepath.Dir(dir) {
				fi, _ := getFileInfoAndStat(inDestRoot(dir))
				Expect(fi.IsDir()).To(BeTrue(), dir)
			}
			Expect(getFileContent(inDestRoot(wantFile))).To(Equal("copied"))
		},
		Entry("40 symlinks are followed", 40, 0, "usr/bin/sub/file"),
		Entry("a symlink in place of the 41st is replaced", 41, 0, "bin/sub/file"),
		Entry("40 symlinks are followed, in two directories", 39, 1, "usr/bin/real/file"),
		Entry("a symlink in place of the 41st is replaced, in two directories", 40, 1, "usr/bin/sub/file"),
	)

	DescribeTable("copies entries that land on one path through a symlink in the order they are walked",
		func(link, dir string, runs int) {
			// Both source directories have the file, and the one walked last is copied over the other.
			firstDir, lastDir := min(link, dir), max(link, dir)
			for _, srcDir := range []string{firstDir, lastDir} {
				Expect(os.Mkdir(filepath.Join(tmpSrc, srcDir), 0o755)).To(Succeed())
			}
			writeBigFile(filepath.Join(firstDir, "file"))
			Expect(os.WriteFile(filepath.Join(tmpSrc, lastDir, "file"), []byte("last"), 0o644)).To(Succeed())
			Expect(os.Mkdir(inDestRoot(dir), 0o755)).To(Succeed())
			symlinkInDestRoot(map[string]string{link: dir})

			copyRec, err := copyrec.New(tmpSrc, destRoot, copyrec.Options{DestRoot: destRoot, Parallelism: 2})
			Expect(err).ToNot(HaveOccurred())
			for range runs {
				Expect(copyRec.Run(ctx)).To(Succeed())
			}

			Expect(getFileContent(inDestRoot(filepath.Join(dir, "file")))).To(Equal("last"))
		},
		Entry("a copy started before the symlink, then a copy through the symlink", "zbin", "abin", 1),
		Entry("a copy through the symlink, then a copy of an entry walked after it", "abin", "zdir", 1),
		Entry("a copy through the symlink, then a copy of an entry walked after it, run twice", "abin", "zdir", 2),
	)

	DescribeTable("copies entries in the order they are walked once a copied symlink makes them land on one path",
		func(opts copyrec.Options) {
			// a/back leads to the dest root: the symlink copied to a/back/a replaces the directory a, and
			// a/file lands on z/file, which is copied next.
			for _, srcDir := range []string{"a/back", "z"} {
				Expect(os.MkdirAll(filepath.Join(tmpSrc, srcDir), 0o755)).To(Succeed())
			}
			Expect(os.Symlink("z", filepath.Join(tmpSrc, "a", "back", "a"))).To(Succeed())
			writeBigFile("a/file")
			Expect(os.WriteFile(filepath.Join(tmpSrc, "z", "file"), []byte("last"), 0o644)).To(Succeed())
			for _, dir := range []string{"a", "z"} {
				Expect(os.Mkdir(inDestRoot(dir), 0o755)).To(Succeed())
			}
			symlinkInDestRoot(map[string]string{"a/back": ".."})

			Expect(copyToDestRoot(opts)).To(Succeed())

			Expect(os.Readlink(inDestRoot("a"))).To(Equal("z"))
			Expect(getFileContent(inDestRoot("z/file"))).To(Equal("last"))
		},
		Entry("with one copy at a time", copyrec.Options{}),
		Entry("with copies run concurrently", copyrec.Options{Parallelism: 8}),
	)

	Describe("with copies started before a symlink", func() {
		// The big files keep both workers busy: the copy of the entry walked after them is not started
		// when the walk gets to zbin.
		BeforeEach(func() {
			for _, srcDir := range []string{"aaa", "zbin"} {
				Expect(os.Mkdir(filepath.Join(tmpSrc, srcDir), 0o755)).To(Succeed())
			}
			writeBigFile("aaa/f0")
			writeBigFile("aaa/f1")
			Expect(os.WriteFile(filepath.Join(tmpSrc, "zbin", "tool"), []byte("copied"), 0o755)).To(Succeed())
		})

		It("follows the symlink once they are done", func() {
			// The symlink copied to adir is what zbin leads through, to no directory inside the dest root.
			Expect(os.Symlink(hostDir, filepath.Join(tmpSrc, "adir"))).To(Succeed())
			Expect(os.Mkdir(inDestRoot("adir"), 0o755)).To(Succeed())
			symlinkInDestRoot(map[string]string{"zbin": "adir"})

			Expect(copyToDestRoot(copyrec.Options{Parallelism: 2})).To(Succeed())

			Expect(os.Readlink(inDestRoot("adir"))).To(Equal(hostDir))
			Expect(getFileContent(inDestRoot("zbin/tool"))).To(Equal("copied"))
			expectHostUntouched()
		})

		It("fails with the error of one of them, leaving the symlink as it is", func() {
			if os.Geteuid() == 0 {
				Skip("root reads a file that has no permissions")
			}
			Expect(os.WriteFile(filepath.Join(tmpSrc, "aaa", "unreadable"), nil, 0o000)).To(Succeed())
			symlinkInDestRoot(map[string]string{"zbin": "missing"})

			Expect(copyToDestRoot(copyrec.Options{Parallelism: 2})).To(MatchError(os.ErrPermission))

			Expect(os.Readlink(inDestRoot("zbin"))).To(Equal("missing"))
		})

		DescribeTable("copies everything when it is run again once the error is gone",
			func(withDestRoot bool) {
				if os.Geteuid() == 0 {
					Skip("root reads a file that has no permissions")
				}
				unreadable := filepath.Join(tmpSrc, "aaa", "unreadable")
				Expect(os.WriteFile(unreadable, []byte("readable now"), 0o000)).To(Succeed())
				opts := copyrec.Options{Parallelism: 2}
				if withDestRoot {
					opts.DestRoot = destRoot
				}
				copyRec, err := copyrec.New(tmpSrc, destRoot, opts)
				Expect(err).ToNot(HaveOccurred())
				Expect(copyRec.Run(ctx)).To(MatchError(os.ErrPermission))

				Expect(os.Chmod(unreadable, 0o644)).To(Succeed())
				Expect(copyRec.Run(ctx)).To(Succeed())

				Expect(getFileContent(inDestRoot("aaa/unreadable"))).To(Equal("readable now"))
				Expect(getFileContent(inDestRoot("zbin/tool"))).To(Equal("copied"))
			},
			Entry("with a dest root", true),
			Entry("without a dest root", false),
		)
	})

	DescribeTable("checks the directories on the way again once one of them is replaced, with entries matched one by one",
		func(dir string) {
			// a leads to real, and real/up back to the dest root. On the path to dir, the last a is the 41st
			// symlink: it leads to no directory there and is replaced, and then the path no longer leads through it.
			Expect(os.MkdirAll(filepath.Join(tmpSrc, dir), 0o755)).To(Succeed())
			for _, file := range []string{"file1", "file2"} {
				Expect(os.WriteFile(filepath.Join(tmpSrc, dir, file), []byte(file), 0o644)).To(Succeed())
			}
			Expect(os.Mkdir(inDestRoot("real"), 0o755)).To(Succeed())
			symlinkInDestRoot(map[string]string{"a": "real", "real/up": ".."})

			Expect(copyToDestRoot(copyrec.Options{MatchFile: func(string) (bool, error) { return true, nil }})).To(Succeed())

			// Both files are in one directory, on a path without symlinks.
			for _, file := range []string{"file1", "file2"} {
				Expect(getFileContent(inDestRoot(filepath.Join(dir, file)))).To(Equal(file))
			}
			Expect(inDestRoot("a/sub")).ToNot(BeADirectory())
		},
		Entry("a directory in the middle of the chain", strings.Repeat("a/up/", 20)+"a/sub"),
		Entry("the last directory of the chain", strings.Repeat("a/up/", 20)+"a"),
	)

	It("fails, leaving the host as it is, once a copied symlink replaces a directory that dest is in with a symlink out of the dest root", func() {
		// dest/up leads to the dest root: the symlink copied to dest/up/link replaces the directory link,
		// and the path of dest then leads out of the dest root.
		Expect(os.Mkdir(filepath.Join(tmpSrc, "up"), 0o755)).To(Succeed())
		Expect(os.Symlink(hostDir, filepath.Join(tmpSrc, "up", "link"))).To(Succeed())
		Expect(os.WriteFile(filepath.Join(tmpSrc, "zz"), []byte("copied"), 0o644)).To(Succeed())
		Expect(os.MkdirAll(inDestRoot("link/dest"), 0o755)).To(Succeed())
		symlinkInDestRoot(map[string]string{"link/dest/up": "../.."})

		copyRec, err := copyrec.New(tmpSrc, inDestRoot("link/dest"), copyrec.Options{DestRoot: destRoot})
		Expect(err).ToNot(HaveOccurred())
		Expect(copyRec.Run(ctx)).To(MatchError(ContainSubstring("path escapes from parent")))

		Expect(os.Readlink(inDestRoot("link"))).To(Equal(hostDir))
		expectHostUntouched()
	})

	DescribeTable("replaces a kept symlink once a copied symlink makes it lead to no directory inside the dest root",
		func(file string) {
			// abin leads to zdir, and abin/up back to the dest root: the symlink copied to abin/up/zdir
			// replaces the directory zdir.
			Expect(os.MkdirAll(filepath.Join(tmpSrc, "abin", "up"), 0o755)).To(Succeed())
			Expect(os.Symlink(hostDir, filepath.Join(tmpSrc, "abin", "up", "zdir"))).To(Succeed())
			Expect(os.MkdirAll(filepath.Dir(filepath.Join(tmpSrc, file)), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(tmpSrc, file), []byte("copied"), 0o644)).To(Succeed())
			Expect(os.Mkdir(inDestRoot("zdir"), 0o755)).To(Succeed())
			symlinkInDestRoot(map[string]string{"abin": "zdir", "zdir/up": ".."})

			Expect(copyToDestRoot(copyrec.Options{})).To(Succeed())

			fi, _ := getFileInfoAndStat(inDestRoot("abin"))
			Expect(fi.IsDir()).To(BeTrue())
			Expect(getFileContent(inDestRoot(file))).To(Equal("copied"))
			Expect(os.Readlink(inDestRoot("zdir"))).To(Equal(hostDir))
			expectHostUntouched()
		},
		Entry("before a file is copied through it", "abin/zz"),
		Entry("before a directory is copied through it", "abin/zz/file"),
	)

	It("copies a directory to the dest root itself", func() {
		Expect(os.Chmod(tmpSrc, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(tmpSrc, "file"), []byte("copied"), 0o644)).To(Succeed())

		Expect(copyToDestRoot(copyrec.Options{})).To(Succeed())

		fi, _ := getFileInfoAndStat(destRoot)
		Expect(fi.Mode().String()).To(Equal(os.FileMode(0o700 | os.ModeDir).String()))
		Expect(getFileContent(inDestRoot("file"))).To(Equal("copied"))
	})

	It("creates the missing directories on the way to dest", func() {
		Expect(os.WriteFile(filepath.Join(tmpSrc, "file"), []byte("copied"), 0o644)).To(Succeed())

		copyRec, err := copyrec.New(tmpSrc, inDestRoot("new/dir/dest"), copyrec.Options{DestRoot: destRoot})
		Expect(err).ToNot(HaveOccurred())
		Expect(copyRec.Run(ctx)).To(Succeed())

		Expect(getFileContent(inDestRoot("new/dir/dest/file"))).To(Equal("copied"))
	})

	It("fails when the parent directory of dest is missing and is not to be created", func() {
		copyRec, err := copyrec.New(tmpSrc, inDestRoot("new/dest"), copyrec.Options{DestRoot: destRoot, AbortIfDestParentDirNotExists: true})
		Expect(err).ToNot(HaveOccurred())
		Expect(copyRec.Run(ctx)).To(MatchError(ContainSubstring("does not exist")))

		Expect(inDestRoot("new")).ToNot(BeADirectory())
	})

	DescribeTable("fails when a symlink on the way to the parent directory of dest is absolute or leads above the dest root",
		func(target, dest string) {
			Expect(os.WriteFile(filepath.Join(tmpSrc, "file"), []byte("copied"), 0o644)).To(Succeed())
			Expect(os.MkdirAll(inDestRoot("HOST"), 0o755)).To(Succeed())
			symlinkInDestRoot(map[string]string{"link": target})

			copyRec, err := copyrec.New(tmpSrc, inDestRoot(dest), copyrec.Options{DestRoot: destRoot})
			Expect(err).ToNot(HaveOccurred())
			Expect(copyRec.Run(ctx)).ToNot(Succeed())

			Expect(os.Readlink(inDestRoot("link"))).To(Equal(strings.ReplaceAll(target, "HOST", hostDir)))
			expectHostUntouched()
		},
		Entry("absolute symlink in place of the parent directory", "HOST", "link/dest"),
		Entry("absolute symlink above the parent directory", "HOST", "link/sub/dest"),
		Entry("symlink leading above the dest root in place of the parent directory", "../../host", "link/dest"),
		Entry("symlink leading above the dest root above the parent directory", "../../host", "link/sub/dest"),
	)

	It("replaces a dest symlink to a directory outside the dest root with a copied file", func() {
		Expect(os.WriteFile(filepath.Join(tmpSrc, "file"), []byte("copied"), 0o644)).To(Succeed())
		symlinkInDestRoot(map[string]string{"link": "HOST"})

		copyRec, err := copyrec.New(filepath.Join(tmpSrc, "file"), inDestRoot("link"), copyrec.Options{DestRoot: destRoot})
		Expect(err).ToNot(HaveOccurred())
		Expect(copyRec.Run(ctx)).To(Succeed())

		Expect(getFileContent(inDestRoot("link"))).To(Equal("copied"))
		expectHostUntouched()
	})

	It("replaces a dest symlink to a directory outside the dest root with a copied symlink, as it is", func() {
		Expect(os.Symlink("./file", filepath.Join(tmpSrc, "symlink"))).To(Succeed())
		symlinkInDestRoot(map[string]string{"link": "HOST"})

		copyRec, err := copyrec.New(filepath.Join(tmpSrc, "symlink"), inDestRoot("link"), copyrec.Options{DestRoot: destRoot})
		Expect(err).ToNot(HaveOccurred())
		Expect(copyRec.Run(ctx)).To(Succeed())

		Expect(os.Readlink(inDestRoot("link"))).To(Equal("./file"))
		expectHostUntouched()
	})

	DescribeTable("refuses a dest outside the dest root",
		func(dest string) {
			_, err := copyrec.New(tmpSrc, inDestRoot(dest), copyrec.Options{DestRoot: destRoot})
			Expect(err).To(MatchError(ContainSubstring("is not inside dest root")))
		},
		Entry("a directory outside the dest root", "../../host"),
		Entry("a path that starts with the path of the dest root", "../root-other/dest"),
	)
})

// getOtherUserGroup returns a group that the user can give files to, and does not create them with, or
// skips the spec.
func getOtherUserGroup() int {
	if os.Geteuid() == 0 {
		return os.Getegid() + 1
	}

	groups, err := os.Getgroups()
	Expect(err).ToNot(HaveOccurred())

	for _, group := range groups {
		if group != os.Getegid() {
			return group
		}
	}

	Skip("the user is in a single group")
	return 0
}
