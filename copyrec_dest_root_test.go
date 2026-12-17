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
			Entry("symlink leading above the dest root", map[string]string{"bin": "../../usr/bin"}, "usr/bin", copyrec.Options{}),
			Entry("absolute symlink", map[string]string{"bin": "HOST"}, "HOST", copyrec.Options{}),
			Entry("relative symlink to an absolute symlink", map[string]string{"bin": "opt", "opt": "HOST"}, "HOST", copyrec.Options{}),
		)

		DescribeTable("replaces a symlink that leads to no directory inside the dest root with a directory",
			func(links map[string]string) {
				symlinkInDestRoot(links)

				Expect(copyToDestRoot(copyrec.Options{})).To(Succeed())

				fi, _ := getFileInfoAndStat(inDestRoot("bin"))
				Expect(fi.Mode().String()).To(Equal(os.FileMode(0o750 | os.ModeDir).String()))
				Expect(getFileContent(inDestRoot("bin/tool"))).To(Equal("copied"))
				Expect(getFileContent(inDestRoot("usr/bin/keep"))).To(Equal("keep"))
				expectHostUntouched()
			},
			Entry("symlink loop", map[string]string{"bin": "loop", "loop": "bin"}),
			Entry("dangling symlink", map[string]string{"bin": "missing"}),
			Entry("symlink to a file", map[string]string{"bin": "usr/bin/keep"}),
			Entry("symlink to a path below a file", map[string]string{"bin": "usr/bin/keep/sub"}),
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
	})

	// The files of busyDir keep the two workers of busyOptions busy, so the copy of its last file is still
	// queued when the walk gets to the next entries.
	const lastBusyFile = "f11"
	busyOptions := copyrec.Options{Parallelism: 2}
	writeBusyDir := func(busyDir string) {
		Expect(os.Mkdir(filepath.Join(tmpSrc, busyDir), 0o755)).To(Succeed())
		for i := 0; i < 12; i++ {
			Expect(os.WriteFile(filepath.Join(tmpSrc, busyDir, fmt.Sprintf("f%02d", i)), make([]byte, 2<<20), 0o644)).To(Succeed())
		}
	}

	DescribeTable("copies entries that land on one path through a symlink in the order they are walked",
		func(link, dir string) {
			// Both source directories have the file, and the one walked last is copied over the other.
			firstDir, lastDir := min(link, dir), max(link, dir)
			writeBusyDir(firstDir)
			Expect(os.Mkdir(filepath.Join(tmpSrc, lastDir), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(tmpSrc, lastDir, lastBusyFile), []byte("last"), 0o644)).To(Succeed())
			Expect(os.Mkdir(inDestRoot(dir), 0o755)).To(Succeed())
			symlinkInDestRoot(map[string]string{link: dir})

			Expect(copyToDestRoot(busyOptions)).To(Succeed())

			Expect(getFileContent(inDestRoot(filepath.Join(dir, lastBusyFile)))).To(Equal("last"))
		},
		Entry("queued copies first, then a copy through the symlink", "zbin", "abin"),
		Entry("copies through the symlink first, then a queued copy", "abin", "zdir"),
	)

	It("resolves a symlink after the copies queued before it", func() {
		// The symlink copied to adir is what zbin leads through once it is copied.
		writeBusyDir("aaa")
		Expect(os.Symlink(hostDir, filepath.Join(tmpSrc, "adir"))).To(Succeed())
		Expect(os.Mkdir(filepath.Join(tmpSrc, "zbin"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(tmpSrc, "zbin", "tool"), []byte("copied"), 0o755)).To(Succeed())
		Expect(os.Mkdir(inDestRoot("adir"), 0o755)).To(Succeed())
		symlinkInDestRoot(map[string]string{"zbin": "adir"})

		Expect(copyToDestRoot(busyOptions)).To(Succeed())

		Expect(os.Readlink(inDestRoot("adir"))).To(Equal(hostDir))
		Expect(getFileContent(inDestRoot("zbin/tool"))).To(Equal("copied"))
		expectHostUntouched()
	})

	It("fails instead of writing outside the dest root when a copied symlink replaces a directory a kept symlink leads to", func() {
		// abin leads to zdir, and abin/up back to the dest root: the symlink copied to abin/up/zdir replaces
		// zdir, the directory abin/zz is copied into next.
		Expect(os.MkdirAll(filepath.Join(tmpSrc, "abin", "up"), 0o755)).To(Succeed())
		Expect(os.Symlink(hostDir, filepath.Join(tmpSrc, "abin", "up", "zdir"))).To(Succeed())
		Expect(os.WriteFile(filepath.Join(tmpSrc, "abin", "zz"), []byte("copied"), 0o644)).To(Succeed())
		Expect(os.Mkdir(inDestRoot("zdir"), 0o755)).To(Succeed())
		symlinkInDestRoot(map[string]string{"abin": "zdir", "zdir/up": ".."})

		Expect(copyToDestRoot(copyrec.Options{})).ToNot(Succeed())

		expectHostUntouched()
	})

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

	DescribeTable("fails when a symlink on the way to the parent directory of dest is absolute or leads out of the dest root",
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

	It("refuses a dest outside the dest root", func() {
		_, err := copyrec.New(tmpSrc, hostDir, copyrec.Options{DestRoot: destRoot})
		Expect(err).To(MatchError(ContainSubstring("is not inside dest root")))
	})
})
