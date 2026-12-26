package isolate

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

// insideName is what the process that makes the root directory is called by.
// It is this program, started again, and becomes the engine (Inside).
const insideName = "tfbraid (isolated engine)"

// plan is what that process is told, through a pipe.
type plan struct {
	Root  string // an empty directory to mount the new root over
	Dir   string // where the engine runs
	Home  string // an empty directory of its own, if it can have one
	Binds []Bind
	// Argv is the engine and its arguments. Without it nothing is run: that
	// is how Check finds out whether all of this works.
	Argv []string
}

// Capabilities by number, and the calls that package syscall has no names for.
const (
	capSetpcap     = 8
	capSysAdmin    = 21
	capSysResource = 24

	prCapbsetDrop     = 24
	prSetNoNewPrivs   = 38
	prCapAmbient      = 47
	ambientClearAll   = 4
	keyctlJoinSession = 1

	// The same on every architecture.
	sysCloseRange   = 436
	sysMountSetattr = 442

	closeRangeCloexec = 4
	atRecursive       = 0x8000
	attrRdonly        = 1
	attrNosuid        = 2
	attrNodev         = 4
	capabilityVersion = 0x20080522
	specFD, answerFD  = 3, 4
)

// refusal is what that process answers if it does not become the engine.
type refusal struct{ Kind, Reason string }

const (
	refusedByKernel = "kernel"
	refusedByFiles  = "files"
	refusedStart    = "start"
)

// Check makes everything that an engine would run in, and runs nothing in it.
func Check(s *Settings) error {
	cmd := exec.Command("/proc/self/exe")
	cmd.Dir = "/"
	cmd.Env = os.Environ()
	started, err := s.command(cmd, Run, nil, nil)
	if err != nil {
		return err
	}
	if err := started(cmd.Start()); err != nil {
		cmd.Wait()
		return err
	}
	if err := cmd.Wait(); err != nil {
		return namespaces("make the root directory", err)
	}
	return nil
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func namespaces(step string, err error) error {
	return errtext.Errorf("%w. The step that failed: %s: %w", ErrNamespaces, errtext.Printed(step), err)
}

// Command changes cmd, which is not started yet, so that it runs the same
// program isolated: with binds beside what every engine sees. The function
// that it returns must be called right after the start, with its error or nil.
// It returns when the engine has begun, or with the reason why it has not;
// the process, if there is one, ends by itself then.
func (s *Settings) Command(cmd *exec.Cmd, phase Phase, binds []Bind) (started func(error) error, err error) {
	argv := slices.Clone(cmd.Args)
	argv[0] = cmd.Path
	return s.command(cmd, phase, binds, argv)
}

func (s *Settings) command(cmd *exec.Cmd, phase Phase, binds []Bind, argv []string) (started func(error) error, err error) {
	if s.Mount == "" || !filepath.IsAbs(cmd.Dir) {
		return nil, errors.New("isolate: no place for the root directory, or a directory that is not absolute")
	}
	cmd.Env, _ = s.Variables(cmd.Env, phase)
	p := plan{Root: s.Mount, Dir: cmd.Dir, Argv: argv}
	for _, place := range systemPlaces {
		if _, err := os.Lstat(place); err == nil {
			p.Binds = append(p.Binds, Bind{Path: place})
		}
	}
	for _, f := range s.Files {
		p.Binds = append(p.Binds, Bind{Path: f})
	}
	if home := os.Getenv("HOME"); phase == Init && filepath.IsAbs(home) {
		for _, name := range homeConfig {
			if f := filepath.Join(home, name); exists(f) {
				p.Binds = append(p.Binds, Bind{Path: f})
			}
		}
	}
	for _, v := range cmd.Env {
		name, value, _ := strings.Cut(v, "=")
		if !filepath.IsAbs(value) {
			continue
		}
		switch name {
		case "HOME":
			if value = filepath.Clean(value); value != "/" {
				p.Home = value
			}
		case cacheVariable:
			// Only init writes there: what a plan of one change puts into the
			// cache would run in the jobs of others.
			p.Binds = append(p.Binds, Bind{Path: value, Write: phase == Init})
		case configVariable:
			p.Binds = append(p.Binds, Bind{Path: value})
		}
	}
	if len(argv) > 0 {
		p.Binds = append(p.Binds, Bind{Path: argv[0]})
	}
	p.Binds = append(p.Binds, binds...)

	specRead, specWrite, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	answerRead, answerWrite, err := os.Pipe()
	if err != nil {
		specRead.Close()
		specWrite.Close()
		return nil, err
	}
	// This very program, also if its file was replaced since it started.
	cmd.Path, cmd.Args = "/proc/self/exe", []string{insideName}
	cmd.ExtraFiles = []*os.File{specRead, answerWrite}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	uid, gid := os.Getuid(), os.Getgid()
	a := cmd.SysProcAttr
	a.Cloneflags |= syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS | syscall.CLONE_NEWPID | syscall.CLONE_NEWIPC
	a.UidMappings = []syscall.SysProcIDMap{{ContainerID: uid, HostID: uid, Size: 1}}
	a.GidMappings = []syscall.SysProcIDMap{{ContainerID: gid, HostID: gid, Size: 1}}
	a.AmbientCaps = []uintptr{capSetpcap, capSysAdmin, capSysResource} // given up before the engine
	return func(startErr error) error {
		defer answerRead.Close()
		specRead.Close()
		answerWrite.Close()
		if startErr != nil {
			specWrite.Close()
			return namespaces("start in new namespaces", startErr)
		}
		// If the process has ended, the answer says more than this error.
		sent := json.NewEncoder(specWrite).Encode(p)
		specWrite.Close()
		answer, err := io.ReadAll(answerRead)
		switch {
		case err != nil:
			return err
		case len(answer) > 0:
			var no refusal
			if json.Unmarshal(answer, &no) != nil {
				return namespaces("make the root directory", errors.New("the answer cannot be read"))
			}
			switch no.Kind {
			case refusedByKernel:
				return errtext.Errorf("%w. The step that failed: %s", ErrNamespaces, errtext.Printed(no.Reason))
			case refusedStart:
				return errtext.Errorf("-isolate: the engine does not start: %s. Only a program that needs nothing beside the system "+
					"can run there: name the engine itself with -engine, and not a script of a version manager", errtext.Printed(no.Reason))
			}
			return errtext.Errorf("-isolate: %s", errtext.Printed(no.Reason))
		case sent != nil:
			return namespaces("start in new namespaces", sent)
		}
		return nil
	}, nil
}

// Inside turns the process that Command starts into the engine, and returns
// for every other. main calls it first.
//
// Nobody else can use it: it needs its name, which no command line gives, to
// be the first process of a PID namespace, and what it does in a pipe that it
// was started with. Someone who arranges all of that has made the namespaces
// before, and gets there a program of their own, with less than they had.
func Inside() {
	if len(os.Args) != 1 || os.Args[0] != insideName || os.Getpid() != 1 {
		return
	}
	// Credentials belong to a thread, and so does what exec keeps.
	runtime.LockOSThread()
	spec, answer := os.NewFile(specFD, "spec"), os.NewFile(answerFD, "answer")
	syscall.CloseOnExec(specFD)
	syscall.CloseOnExec(answerFD)
	refuse := func(kind, reason string) {
		json.NewEncoder(answer).Encode(refusal{kind, reason})
		os.Exit(125)
	}
	var p plan
	if err := json.NewDecoder(spec).Decode(&p); err != nil {
		refuse(refusedByFiles, "read what to do: "+err.Error())
	}
	if failed := p.enter(); failed != nil {
		kind := refusedByFiles
		if failed.kernel {
			kind = refusedByKernel
		}
		refuse(kind, failed.what+": "+failed.err.Error())
	}
	if len(p.Argv) == 0 {
		os.Exit(0)
	}
	refuse(refusedStart, syscall.Exec(p.Argv[0], p.Argv, os.Environ()).Error())
}

// step is an error with what failed, and whether the kernel refused it.
type step struct {
	what   string
	err    error
	kernel bool
}

// old is where the root directory of the job is while the new one is made.
const old = "/.old"

// enter makes the root directory, goes there, and gives up every privilege.
func (p *plan) enter() (failed *step) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case step:
			failed = &r
		default:
			panic(r)
		}
	}()
	must := func(what string, err error) {
		if err != nil {
			panic(step{what, err, true})
		}
	}
	file := func(what string, err error) {
		if err != nil {
			panic(step{what, err, false})
		}
	}

	// What is to be seen, by the path that it has without any link: once the
	// root is another, a link would lead elsewhere.
	type entry struct {
		Bind
		real string // empty for an empty directory
		dir  bool
		mode string
	}
	entries := []entry{{Bind: Bind{Path: "/tmp"}, mode: "1777"}}
	if p.Home != "" && p.Home != "/tmp" {
		entries = append(entries, entry{Bind: Bind{Path: p.Home}, mode: "700"})
	}
	links := map[string]string{}
	for _, b := range p.Binds {
		b.Path = filepath.Clean(b.Path)
		if to, err := os.Readlink(b.Path); err == nil && filepath.Dir(b.Path) == "/" {
			links[b.Path] = to // /bin, where it is usr/bin
			continue
		}
		real, err := filepath.EvalSymlinks(b.Path)
		if errors.Is(err, fs.ErrNotExist) && slices.Contains(systemPlaces, b.Path) {
			continue // a link to nothing
		}
		file("find "+strconv.Quote(b.Path), err)
		info, err := os.Stat(real)
		file("find "+strconv.Quote(b.Path), err)
		entries = append(entries, entry{Bind: b, real: real, dir: info.IsDir()})
	}
	// What is around comes before what is in it.
	depth := func(path string) int { return strings.Count(path, "/") }
	slices.SortStableFunc(entries, func(a, b entry) int { return depth(a.Path) - depth(b.Path) })

	tmpfs := func(at, mode string) {
		must("mount a directory in memory", syscall.Mount("tmpfs", at, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode="+mode))
	}
	must("keep mounts apart", syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""))
	tmpfs(p.Root, "755")
	must("change the root directory", os.Mkdir(filepath.Join(p.Root, old), 0o700))
	must("change the root directory", syscall.PivotRoot(p.Root, filepath.Join(p.Root, old)))
	must("change the root directory", os.Chdir("/"))

	for path, to := range links {
		must("make a link of the system", os.Symlink(to, path))
	}
	for _, e := range entries {
		if e.real == "" {
			if err := os.MkdirAll(e.Path, 0o755); err != nil {
				continue // below a place that can only be read, such as a home in /usr
			}
			tmpfs(e.Path, e.mode)
			continue
		}
		from := old + e.real
		if !e.Write {
			a, errA := os.Stat(from)
			b, errB := os.Stat(e.Path)
			if errA == nil && errB == nil && os.SameFile(a, b) {
				continue // it is seen already, as an engine in /usr
			}
		}
		file("make a place for "+strconv.Quote(e.Path), makePlace(e.Path, e.dir))
		must("show "+strconv.Quote(e.Path), syscall.Mount(from, e.Path, "", syscall.MS_BIND|syscall.MS_REC, ""))
		attr := uint64(attrNosuid | attrNodev)
		if !e.Write {
			attr |= attrRdonly
		}
		must("protect "+strconv.Quote(e.Path), setAttributes(e.Path, attr))
	}

	must("make /proc", os.MkdirAll("/proc", 0o755))
	must("mount /proc", syscall.Mount("proc", "/proc", "proc", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""))
	// No namespaces in this one: they would give capabilities again, over
	// nothing of the job, but over more of the kernel.
	must("allow no further namespaces", os.WriteFile("/proc/sys/user/max_user_namespaces", []byte("0"), 0))
	// Settings of the kernel ask who writes, and not for a capability: where
	// tfbraid runs as root, the engine could change those of the machine, and
	// have a program of its own run outside.
	must("protect /proc", setAttributes("/proc", attrRdonly))
	must("make /dev", os.MkdirAll("/dev", 0o755))
	for _, name := range []string{"/dev/null", "/dev/zero", "/dev/full", "/dev/random", "/dev/urandom"} {
		must("make /dev", makePlace(name, false))
		must("show "+name, syscall.Mount(old+name, name, "", syscall.MS_BIND, ""))
		// These are the files of the machine. Whoever owns one, as root does,
		// can change its mode without a capability; what is read from the
		// device and written to it passes a mount that is read-only.
		must("protect "+name, setAttributes(name, attrRdonly|attrNosuid))
	}
	must("take the input and the output of the engine", standardFiles())
	for name, to := range map[string]string{"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2"} {
		must("make /dev", os.Symlink(to, "/dev/"+name))
	}
	must("leave the old root directory", syscall.Unmount(old, syscall.MNT_DETACH))
	must("leave the old root directory", os.Remove(old))
	must("protect the root directory", syscall.Mount("", "/", "", syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY|syscall.MS_NOSUID|syscall.MS_NODEV, ""))
	file("go to the directory of the engine", os.Chdir(p.Dir))

	// Nothing that this process was started with stays open but the three
	// that an engine has: whoever started tfbraid can have left some.
	if _, _, e := syscall.RawSyscall(sysCloseRange, 3, ^uintptr(0)>>1&0xffffffff, closeRangeCloexec); e != 0 {
		must("close files", e)
	}
	// Keys of the kernel are found through the session. Where a filter
	// forbids this call, it forbids it to the engine as well.
	if _, _, e := syscall.RawSyscall(syscall.SYS_KEYCTL, keyctlJoinSession, 0, 0); e != 0 && e != syscall.EPERM && e != syscall.ENOSYS {
		must("leave the keys of the session", e)
	}
	prctl := func(option, a, b uintptr) error {
		if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, option, a, b, 0, 0, 0); e != 0 {
			return e
		}
		return nil
	}
	const giveUp = "give up capabilities"
	must(giveUp, prctl(prCapAmbient, ambientClearAll, 0))
	for c := uintptr(0); c < 64; c++ {
		if err := prctl(prCapbsetDrop, c, 0); err == syscall.EINVAL {
			break // the kernel has no more
		} else if err != nil {
			must(giveUp, err)
		}
	}
	header := struct {
		version uint32
		pid     int32
	}{version: capabilityVersion}
	var none [2]struct{ effective, permitted, inheritable uint32 }
	if _, _, e := syscall.RawSyscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&header)), uintptr(unsafe.Pointer(&none)), 0); e != 0 {
		must(giveUp, e)
	}
	must(giveUp, prctl(prSetNoNewPrivs, 1, 0))
	return nil
}

// standardFiles leaves the engine no file that was opened outside, through a
// mount that can be written to. Its input becomes the new /dev/null. Its output
// has to be a pipe without a name, or nowhere, which becomes /dev/null as well.
func standardFiles() error {
	const pipefs = 0x50495045
	null, err := syscall.Open("/dev/null", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(null)
	var there syscall.Stat_t
	if err := syscall.Fstat(null, &there); err != nil {
		return err
	}
	for fd := range 3 {
		var is syscall.Stat_t
		var on syscall.Statfs_t
		if err := errors.Join(syscall.Fstat(fd, &is), syscall.Fstatfs(fd, &on)); err != nil {
			return err
		}
		switch {
		case fd == 0, is.Mode&syscall.S_IFMT == syscall.S_IFCHR && is.Rdev == there.Rdev:
			if err := syscall.Dup3(null, fd, 0); err != nil {
				return err
			}
		case on.Type != pipefs:
			return errors.New("the output of the engine is a file of the job, and not a pipe")
		}
	}
	return nil
}

// makePlace makes a directory or an empty file to mount over, unless there is
// one.
func makePlace(at string, dir bool) error {
	if dir {
		return os.MkdirAll(at, 0o755)
	}
	if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(at, os.O_CREATE|os.O_RDONLY, 0o644)
	if err != nil {
		return err
	}
	return f.Close()
}

// setAttributes sets attributes of a mount and of every mount below it. A
// remount would leave those below as they are. Linux 5.12 and newer.
func setAttributes(at string, set uint64) error {
	path, err := syscall.BytePtrFromString(at)
	if err != nil {
		return err
	}
	attr := struct{ set, clear, propagation, userns uint64 }{set: set}
	cwd := -100 // AT_FDCWD
	if _, _, e := syscall.Syscall6(sysMountSetattr, uintptr(cwd), uintptr(unsafe.Pointer(path)), atRecursive,
		uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0); e != 0 {
		return e
	}
	return nil
}
