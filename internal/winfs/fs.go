//go:build windows

// Package winfs exposes the remote server's home directory to Windows
// through WinFsp, using the cgofuse FUSE bindings, with SFTP as the
// transport - the SSH counterpart of the ADB-backed file system in the
// sibling ADB_DroidDrive project.
package winfs

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sshdrive/internal/cache"
	"sshdrive/internal/remote"

	"github.com/pkg/sftp"
	"github.com/winfsp/cgofuse/fuse"
)

// FileInfo is the normalised view of a remote file used for stat caching.
type FileInfo struct {
	Name     string
	Size     int64
	Mode     uint32 // POSIX st_mode (S_IFREG/S_IFDIR/S_IFLNK + permissions)
	UID      uint32
	GID      uint32
	Ino      uint64
	Accessed int64 // Unix nanoseconds
	Modified int64 // Unix nanoseconds
}

type statResult struct {
	info FileInfo
	err  error
}

type listResult struct {
	files []FileInfo
	err   error
}

// Cache settings. Every uncached metadata request is a round-trip to the
// SSH server (tens to a hundred+ milliseconds to a cloud host), and
// Explorer issues them constantly, so the TTLs are deliberately longer
// than the sibling ADB driver's (3s/10s over local USB): a stat stays
// fresh for the whole time Explorer spends rendering one folder, and our
// own mutations invalidate entries immediately - only changes made by
// someone else on the server can be up to this old.
const (
	statTTL    = 30 * time.Second
	statMax    = 4096
	dirTTL     = 60 * time.Second
	dirMax     = 512
	contentTTL = 15 * time.Second

	contentMaxTotal = 64 << 20 // total bytes held by the content cache
	contentMaxFile  = 4 << 20  // largest single file cached whole
	contentMaxFiles = 1024     // bound on the number of cached files
)

type openFile struct {
	file     *sftp.File
	path     string // remote (POSIX) path, for logging/cache invalidation
	name     string // normalised FUSE path, the content-cache key
	append   bool
	writable bool

	// Read-only handles may preload the whole file into the content cache
	// on first read; writable handles never do (their content is being
	// produced locally).
	preloadDone atomic.Bool

	// Per-handle transfer counters, summarised in the operations log when
	// the handle is released (logging every chunk would flood the log).
	readBytes  atomic.Int64
	readOps    atomic.Int64
	writeBytes atomic.Int64
	writeOps   atomic.Int64

	mu sync.Mutex // serialises ReadAt/WriteAt batches on append handles
}

// FileSystem implements fuse.FileSystemInterface on top of an SFTP client.
type FileSystem struct {
	fuse.FileSystemBase

	client     *remote.Client
	sftp       *sftp.Client
	root       string // absolute POSIX path of the mounted directory
	volumeName string

	directoryCache *cache.Cache[string, listResult]
	statCache      *cache.Cache[string, statResult]
	contentCache   *cache.BytesCache

	mu      sync.Mutex
	handles map[uint64]*openFile
	nextFh  atomic.Uint64

	// Cumulative bytes delivered to / accepted from Windows, for the
	// periodic status line in the operations log.
	upBytes   atomic.Int64
	downBytes atomic.Int64

	// listDir singleflight + bounded look-ahead prefetch (see listDir).
	listMu       sync.Mutex
	listInflight map[string]*listCall
	prefetchSem  chan struct{}
	prefetchTask chan struct{}
	ctx          context.Context
	cancelFunc   context.CancelFunc

	closeOnce sync.Once
}

type listCall struct {
	done  chan struct{}
	files []FileInfo
	err   error
}

// New creates a file system rooted at root (an absolute POSIX path on the
// server) on the given SFTP connection.
func New(client *remote.Client, root, volumeName string) *FileSystem {
	ctx, cancel := context.WithCancel(context.Background())
	return &FileSystem{
		client:         client,
		sftp:           client.SFTP(),
		root:           "/" + strings.Trim(root, "/"),
		volumeName:     volumeName,
		directoryCache: cache.New[string, listResult](dirTTL, dirMax),
		statCache:      cache.New[string, statResult](statTTL, statMax),
		contentCache:   cache.NewBytes(contentMaxTotal, contentMaxFiles, contentTTL),
		handles:        make(map[uint64]*openFile),
		listInflight:   make(map[string]*listCall),
		prefetchSem:    make(chan struct{}, 8),
		prefetchTask:   make(chan struct{}, 256),
		ctx:            ctx,
		cancelFunc:     cancel,
	}
}

// MountOptions returns the WinFsp/FUSE mount options used for the drive.
func MountOptions(volumeName string) []string {
	// The POSIX uid/gid/mode reported over SFTP do not describe what the
	// local Windows user may do, and deriving a Windows DACL from them can
	// deny access to server-owned files. Expose a permissive DACL instead
	// and let the server reject operations it does not allow - the same
	// trade-off the ADB driver makes.
	opts := []string{"-o", "FileSecurity=" + fileSecurity}
	if label := sanitizeVolumeName(volumeName); label != "" {
		opts = append(opts, "-o", "volname="+label)
	}
	return opts
}

// fileSecurity is an SDDL descriptor granting Everyone full access. WinFsp's
// FUSE layer merges this DACL into every security descriptor it reports.
const fileSecurity = "D:P(A;;FA;;;WD)"

// sanitizeVolumeName makes a label safe to use as a Windows volume label.
func sanitizeVolumeName(name string) string {
	const invalid = `\/:*?"<>|`
	name = strings.Map(func(r rune) rune {
		if strings.ContainsRune(invalid, r) || r < 0x20 {
			return '_'
		}
		return r
	}, name)

	runes := []rune(name)
	if len(runes) > 32 {
		runes = runes[:32]
	}
	return strings.TrimSpace(string(runes))
}

// Close releases open handles and closes the SFTP/SSH connection.
func (fsys *FileSystem) Close() error {
	var err error
	fsys.closeOnce.Do(func() {
		if fsys.cancelFunc != nil {
			fsys.cancelFunc() // stop prefetch workers
		}
		fsys.mu.Lock()
		for fh, h := range fsys.handles {
			_ = h.file.Close()
			delete(fsys.handles, fh)
		}
		fsys.mu.Unlock()
		if entries, bytes, hits, misses := fsys.contentCache.Stats(); hits+misses > 0 {
			slog.Debug("content cache", "entries", entries, "bytes", bytes, "hits", hits, "misses", misses)
		}
		err = fsys.client.Close()
	})
	return err
}

func (fsys *FileSystem) Destroy() {
	_ = fsys.Close()
}

// Stats returns cumulative transfer counters and content-cache stats, for
// the periodic status line in the operations log.
func (fsys *FileSystem) Stats() (up, down int64, cacheEntries int, cacheBytes, hits, misses int64) {
	entries, bytes, h, m := fsys.contentCache.Stats()
	return fsys.upBytes.Load(), fsys.downBytes.Load(), entries, bytes, h, m
}

// FormatBytes renders a byte count compactly ("946 B", "1.2 KiB", "3.4 MiB").
func FormatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := "KMGT"
	value := float64(n)
	for i := 0; value >= unit && i < len(units); i++ {
		value /= unit
		if value < unit {
			return fmt.Sprintf("%.1f %ciB", value, units[i])
		}
	}
	return fmt.Sprintf("%.1f GiB", value)
}

func (fsys *FileSystem) recordRead(h *openFile, n int) {
	if n <= 0 {
		return
	}
	h.readBytes.Add(int64(n))
	h.readOps.Add(1)
	fsys.downBytes.Add(int64(n))
}

func (fsys *FileSystem) recordWrite(h *openFile, n int) {
	if n <= 0 {
		return
	}
	h.writeBytes.Add(int64(n))
	h.writeOps.Add(1)
	fsys.upBytes.Add(int64(n))
}

// remotePath maps a Windows/FUSE path ("/", "/foo/bar") onto the mounted
// remote root with POSIX separators.
func (fsys *FileSystem) remotePath(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	name = path.Clean(name)
	if fsys.root == "/" {
		return name
	}
	if name == "/" {
		return fsys.root
	}
	return fsys.root + name
}

// normalize is remotePath without the root prefix, for cache keys.
func normalize(name string) string {
	if name == "" {
		return "/"
	}
	name = strings.ReplaceAll(name, "\\", "/")
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	return path.Clean(name)
}

// --- remote metadata -------------------------------------------------------

func (fsys *FileSystem) convert(info os.FileInfo) FileInfo {
	result := FileInfo{
		Name:     info.Name(),
		Size:     info.Size(),
		Modified: info.ModTime().UnixNano(),
		Accessed: info.ModTime().UnixNano(),
	}
	// SFTP v3 has no inode numbers; cgofuse only needs a stable, non-zero
	// value per path, so hash the name.
	h := fnv.New64a()
	_, _ = h.Write([]byte(info.Name()))
	result.Ino = h.Sum64()
	if result.Ino == 0 {
		result.Ino = 1
	}

	switch {
	case info.IsDir():
		result.Mode = fuse.S_IFDIR | uint32(info.Mode().Perm())
	case info.Mode()&fs.ModeSymlink != 0:
		result.Mode = fuse.S_IFLNK | 0o777
	default:
		result.Mode = fuse.S_IFREG | uint32(info.Mode().Perm())
	}
	if sys, ok := info.Sys().(*sftp.FileStat); ok && sys != nil {
		result.UID = sys.UID
		result.GID = sys.GID
		result.Accessed = int64(sys.Atime) * int64(time.Second)
	}
	return result
}

// Stat results are cached under two keys: "l:<path>" for the link itself
// (Lstat, what Getattr asks for) and "s:<path>" for the target (Stat).
// Getattr is by far the most frequent metadata request Explorer makes, so
// both flavours are cached - previously only Stat was, and every Getattr
// cost a round-trip to the server.
func statCacheKey(prefix, name string) string { return prefix + normalize(name) }

func isSymlinkInfo(info FileInfo) bool {
	return info.Mode&fuse.S_IFMT == fuse.S_IFLNK
}

// finishInfo gives info a stable inode derived from its full remote path
// (convert() hashed only the base name, so same-named files in different
// directories would collide).
func (fsys *FileSystem) finishInfo(name string, info FileInfo) FileInfo {
	h := fnv.New64a()
	_, _ = h.Write([]byte(fsys.remotePath(name)))
	info.Ino = h.Sum64()
	if info.Ino == 0 {
		info.Ino = 1
	}
	return info
}

// cacheStat stores info under the key matching how it was obtained, and -
// for non-symlinks, where Lstat and Stat agree - under the other key too.
func (fsys *FileSystem) cacheStat(name string, info FileInfo, followed bool) {
	if followed {
		fsys.statCache.Put(statCacheKey("s:", name), statResult{info: info})
		if !isSymlinkInfo(info) {
			fsys.statCache.Put(statCacheKey("l:", name), statResult{info: info})
		}
		return
	}
	fsys.statCache.Put(statCacheKey("l:", name), statResult{info: info})
	if !isSymlinkInfo(info) {
		fsys.statCache.Put(statCacheKey("s:", name), statResult{info: info})
	}
}

func (fsys *FileSystem) statPath(name string, followSymlinks bool) (FileInfo, error) {
	name = normalize(name)

	if followSymlinks {
		if cached, ok := fsys.statCache.Get(statCacheKey("s:", name)); ok {
			return cached.info, cached.err
		}
		if cached, ok := fsys.statCache.Get(statCacheKey("l:", name)); ok {
			if cached.err != nil {
				return FileInfo{}, cached.err
			}
			if !isSymlinkInfo(cached.info) {
				fsys.statCache.Put(statCacheKey("s:", name), cached)
				return cached.info, nil
			}
			// A cached symlink: its target still needs a Stat.
		}
	} else if cached, ok := fsys.statCache.Get(statCacheKey("l:", name)); ok {
		return cached.info, cached.err
	}

	var info os.FileInfo
	var err error
	if followSymlinks {
		info, err = fsys.sftp.Stat(fsys.remotePath(name))
	} else {
		info, err = fsys.sftp.Lstat(fsys.remotePath(name))
	}
	if err != nil {
		if isNotExist(err) {
			prefix := "l:"
			if followSymlinks {
				prefix = "s:"
			}
			fsys.statCache.Put(statCacheKey(prefix, name), statResult{err: err})
		}
		return FileInfo{}, err
	}
	result := fsys.finishInfo(name, fsys.convert(info))
	fsys.cacheStat(name, result, followSymlinks)
	return result, nil
}

func (fsys *FileSystem) listDir(name string) ([]FileInfo, error) {
	return fsys.listDirPrefetch(name, true)
}

// listDirPrefetch returns a directory listing, coalescing concurrent
// requests for the same directory (singleflight: Explorer and prefetch
// workers happily ask for the same folder at once). When this call is
// the one that actually fetched the listing and prefetch is set, the
// listings of its subdirectories are fetched in the background -
// bounded, one level deep - so a recursive walk (or opening a subfolder
// next) finds them already cached instead of paying a round-trip each.
func (fsys *FileSystem) listDirPrefetch(name string, prefetch bool) ([]FileInfo, error) {
	name = normalize(name)
	if cached, ok := fsys.directoryCache.Get(name); ok {
		if prefetch && cached.err == nil {
			// The listing is warm but its children may not be: keep the
			// one-level look-ahead moving along the traversal path.
			fsys.schedulePrefetch(name, cached.files)
		}
		return cached.files, cached.err
	}

	fsys.listMu.Lock()
	if fsys.listInflight == nil {
		fsys.listInflight = make(map[string]*listCall)
	}
	if call, ok := fsys.listInflight[name]; ok {
		fsys.listMu.Unlock()
		<-call.done
		return call.files, call.err
	}
	call := &listCall{done: make(chan struct{})}
	fsys.listInflight[name] = call
	fsys.listMu.Unlock()

	files, err := fsys.fetchDir(name)

	call.files, call.err = files, err
	fsys.listMu.Lock()
	delete(fsys.listInflight, name)
	fsys.listMu.Unlock()
	close(call.done)

	if err == nil && prefetch {
		fsys.schedulePrefetch(name, files)
	}
	return files, err
}

// fetchDir performs the actual SFTP listing of one directory and primes
// the stat cache with the result.
func (fsys *FileSystem) fetchDir(name string) ([]FileInfo, error) {
	entries, err := fsys.sftp.ReadDir(fsys.remotePath(name))
	if err != nil {
		if isNotExist(err) {
			fsys.directoryCache.Put(name, listResult{err: err})
		}
		return nil, err
	}
	files := make([]FileInfo, 0, len(entries))
	for _, e := range entries {
		info := fsys.finishInfo(path.Join(name, e.Name()), fsys.convert(e))
		files = append(files, info)
		// Prime the stat cache with what ReadDir already told us, so the
		// Getattr Explorer issues for every listed entry is served
		// locally instead of costing one round-trip per file.
		fsys.cacheStat(path.Join(name, e.Name()), info, false)
	}
	fsys.directoryCache.Put(name, listResult{files: files})
	slog.Info(fmt.Sprintf("list %s  (%d entries)", name, len(files)))
	return files, nil
}

// schedulePrefetch starts background listings of parent's subdirectories.
// Concurrency (8) and the number of queued tasks (256) are bounded, the
// work stops with the file system, and a giant directory does not trigger
// prefetching at all - look-ahead is a latency optimisation, not a
// reason to hammer the server.
func (fsys *FileSystem) schedulePrefetch(parent string, files []FileInfo) {
	if fsys.prefetchSem == nil || fsys.ctx == nil || len(files) > 1024 {
		return
	}
	for _, file := range files {
		if !isDirectory(file) {
			continue
		}
		select {
		case <-fsys.ctx.Done():
			return
		case fsys.prefetchTask <- struct{}{}:
		default:
			return // queue full; further look-ahead is not worth it
		}
		child := path.Join(parent, file.Name)
		go func(child string) {
			defer func() { <-fsys.prefetchTask }()
			select {
			case fsys.prefetchSem <- struct{}{}:
				defer func() { <-fsys.prefetchSem }()
			case <-fsys.ctx.Done():
				return
			}
			_, _ = fsys.listDirPrefetch(child, false)
		}(child)
	}
}

func (fsys *FileSystem) triggerUpdate(name string) {
	name = normalize(name)
	fsys.statCache.Erase(statCacheKey("l:", name))
	fsys.statCache.Erase(statCacheKey("s:", name))
	fsys.contentCache.Erase(name)
	fsys.directoryCache.Erase(path.Dir(name))
	fsys.directoryCache.Erase(name)
}

// purgeCaches drops every cached entry. Used after a rename, where the
// cached paths of a whole moved subtree would otherwise stay stale.
func (fsys *FileSystem) purgeCaches() {
	fsys.statCache.Purge()
	fsys.directoryCache.Purge()
	fsys.contentCache.Purge()
}

// --- error mapping ---------------------------------------------------------

func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// errno maps SFTP/OS errors onto FUSE errno values. The SFTP library
// already normalises EOF/no-such-file/permission errors; remaining
// *sftp.StatusError failures carry only the server's message text, so
// those are matched on keywords as a fall-back.
func errno(err error) int {
	if err == nil {
		return 0
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return -fuse.ENOENT
	case errors.Is(err, fs.ErrPermission):
		return -fuse.EACCES
	case errors.Is(err, fs.ErrExist):
		return -fuse.EEXIST
	}

	var statusErr *sftp.StatusError
	if errors.As(err, &statusErr) {
		// SSH_FX_* codes from draft-ietf-secsh-filexfer-13; pkg/sftp
		// exposes them only as a raw uint32.
		switch statusErr.Code {
		case 2, 10: // NoSuchFile, NoSuchPath
			return -fuse.ENOENT
		case 3: // PermissionDenied
			return -fuse.EACCES
		case 11: // FileAlreadyExists
			return -fuse.EEXIST
		case 14: // NoSpaceOnFilesystem
			return -fuse.ENOSPC
		case 18: // DirNotEmpty
			return -fuse.ENOTEMPTY
		case 19: // NotADirectory
			return -fuse.ENOTDIR
		case 24: // FileIsADirectory
			return -fuse.EISDIR
		}
	}

	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "no such file"):
		return -fuse.ENOENT
	case strings.Contains(msg, "file exists"):
		return -fuse.EEXIST
	case strings.Contains(msg, "permission denied"):
		return -fuse.EACCES
	case strings.Contains(msg, "not a directory"):
		return -fuse.ENOTDIR
	case strings.Contains(msg, "is a directory"):
		return -fuse.EISDIR
	case strings.Contains(msg, "directory not empty"):
		return -fuse.ENOTEMPTY
	case strings.Contains(msg, "no space left"):
		return -fuse.ENOSPC
	case strings.Contains(msg, "read-only file system"):
		return -fuse.EROFS
	case strings.Contains(msg, "invalid argument"):
		return -fuse.EINVAL
	case strings.Contains(msg, "file too large"):
		return -fuse.EFBIG
	case strings.Contains(msg, "broken pipe"), strings.Contains(msg, "connection lost"), strings.Contains(msg, "connection reset"), strings.Contains(msg, "use of closed network"):
		return -fuse.EIO
	}

	slog.Debug("file system operation failed", "error", err)
	return -fuse.EIO
}

func flagsFromFuse(flags int) int {
	var result int
	switch flags & fuse.O_ACCMODE {
	case fuse.O_WRONLY:
		result = os.O_WRONLY
	case fuse.O_RDWR:
		result = os.O_RDWR
	default:
		result = os.O_RDONLY
	}
	if flags&fuse.O_CREAT != 0 {
		result |= os.O_CREATE
	}
	if flags&fuse.O_TRUNC != 0 {
		result |= os.O_TRUNC
	}
	if flags&fuse.O_APPEND != 0 {
		result |= os.O_APPEND
	}
	if flags&fuse.O_EXCL != 0 {
		result |= os.O_EXCL
	}
	return result
}

func fillStat(dst *fuse.Stat_t, info FileInfo) {
	dst.Ino = info.Ino
	dst.Mode = info.Mode
	if dst.Mode == 0 {
		dst.Mode = fuse.S_IFREG | 0o644
	}
	dst.Nlink = 1
	dst.Size = info.Size
	dst.Uid = info.UID
	dst.Gid = info.GID
	dst.Blksize = 4096
	if info.Size > 0 {
		dst.Blocks = (info.Size + 511) / 512
	}
	dst.Atim = timespec(info.Accessed)
	dst.Mtim = timespec(info.Modified)
	dst.Ctim = timespec(info.Modified)
	dst.Birthtim = timespec(info.Modified)
}

func timespec(unixNano int64) fuse.Timespec {
	if unixNano <= 0 {
		return fuse.Timespec{}
	}
	return fuse.NewTimespec(time.Unix(0, unixNano))
}

func isDirectory(info FileInfo) bool {
	return info.Mode&fuse.S_IFMT == fuse.S_IFDIR
}

func (fsys *FileSystem) handle(fh uint64) (*openFile, bool) {
	fsys.mu.Lock()
	defer fsys.mu.Unlock()
	h, ok := fsys.handles[fh]
	return h, ok
}

func (fsys *FileSystem) register(h *openFile) uint64 {
	fh := fsys.nextFh.Add(1)
	if fh == 0 {
		fh = fsys.nextFh.Add(1)
	}
	fsys.mu.Lock()
	fsys.handles[fh] = h
	fsys.mu.Unlock()
	return fh
}

// --- FUSE operations -------------------------------------------------------

func (fsys *FileSystem) Getattr(name string, stat *fuse.Stat_t, fh uint64) int {
	if fh != 0 {
		if h, ok := fsys.handle(fh); ok {
			info, err := h.file.Stat()
			if err != nil {
				return errno(err)
			}
			fillStat(stat, fsys.convert(info))
			return 0
		}
	}
	info, err := fsys.statPath(name, false)
	if err != nil {
		return errno(err)
	}
	fillStat(stat, info)
	return 0
}

func (fsys *FileSystem) Opendir(name string) (int, uint64) {
	info, err := fsys.statPath(name, true)
	if err != nil {
		return errno(err), ^uint64(0)
	}
	if !isDirectory(info) {
		return -fuse.ENOTDIR, ^uint64(0)
	}
	return 0, 0
}

func (fsys *FileSystem) Readdir(
	name string,
	fill func(name string, stat *fuse.Stat_t, ofst int64) bool,
	ofst int64,
	fh uint64,
) int {
	info, err := fsys.statPath(name, true)
	if err != nil {
		return errno(err)
	}
	if !isDirectory(info) {
		return -fuse.ENOTDIR
	}

	var self fuse.Stat_t
	fillStat(&self, info)
	if !fill(".", &self, 0) {
		return 0
	}
	if !fill("..", nil, 0) {
		return 0
	}

	files, err := fsys.listDir(name)
	if err != nil {
		return errno(err)
	}
	for _, file := range files {
		var stat fuse.Stat_t
		fillStat(&stat, file)
		if !fill(file.Name, &stat, 0) {
			break
		}
	}
	return 0
}

func (fsys *FileSystem) Releasedir(name string, fh uint64) int {
	return 0
}

func (fsys *FileSystem) Open(name string, flags int) (int, uint64) {
	remoteName := fsys.remotePath(name)
	file, err := fsys.sftp.OpenFile(remoteName, flagsFromFuse(flags))
	if err != nil {
		return errno(err), ^uint64(0)
	}
	// Served from the stat cache when the entry was listed recently.
	if info, err := fsys.statPath(name, false); err == nil && isDirectory(info) {
		_ = file.Close()
		return -fuse.EISDIR, ^uint64(0)
	}
	writable := flags&fuse.O_ACCMODE != fuse.O_RDONLY
	h := &openFile{
		file:     file,
		path:     remoteName,
		name:     normalize(name),
		append:   flags&fuse.O_APPEND != 0,
		writable: writable,
	}
	if writable {
		// The content is about to be produced locally; never serve the
		// previously cached copy to this or a later handle.
		fsys.contentCache.Erase(h.name)
	}
	if flags&(fuse.O_CREAT|fuse.O_TRUNC) != 0 {
		// A newly created/truncated file must not be shadowed by a
		// cached "not exist" or stale size.
		fsys.statCache.Erase(statCacheKey("l:", name))
		fsys.statCache.Erase(statCacheKey("s:", name))
		if flags&fuse.O_CREAT != 0 {
			fsys.directoryCache.Erase(path.Dir(normalize(name)))
		}
	}
	fh := fsys.register(h)
	return 0, fh
}

func (fsys *FileSystem) Create(name string, flags int, mode uint32) (int, uint64) {
	remoteName := fsys.remotePath(name)
	osFlags := flagsFromFuse(flags) | os.O_CREATE
	if osFlags&os.O_RDWR == 0 && osFlags&os.O_WRONLY == 0 {
		osFlags |= os.O_RDWR
	}
	file, err := fsys.sftp.OpenFile(remoteName, osFlags)
	if err != nil {
		return errno(err), ^uint64(0)
	}
	if mode != 0 {
		_ = file.Chmod(fs.FileMode(mode).Perm())
	}
	fh := fsys.register(&openFile{
		file:     file,
		path:     remoteName,
		name:     normalize(name),
		append:   flags&fuse.O_APPEND != 0,
		writable: true,
	})
	slog.Info("+ create " + name)
	fsys.triggerUpdate(name)
	return 0, fh
}

func (fsys *FileSystem) Release(name string, fh uint64) int {
	fsys.mu.Lock()
	h, ok := fsys.handles[fh]
	if ok {
		delete(fsys.handles, fh)
	}
	fsys.mu.Unlock()
	if ok {
		if err := h.file.Close(); err != nil {
			slog.Debug("could not close sftp file", "path", name, "error", err)
		}
		if ops := h.readOps.Load(); ops > 0 {
			slog.Info(fmt.Sprintf("↓ %s  %s in %d reads", name, FormatBytes(h.readBytes.Load()), ops))
		}
		if ops := h.writeOps.Load(); ops > 0 {
			slog.Info(fmt.Sprintf("↑ %s  %s in %d writes", name, FormatBytes(h.writeBytes.Load()), ops))
		}
	}
	// A read-only close changes nothing on the server: keep the stat,
	// listing and content caches warm for the next open. Only a writable
	// handle can have changed size/mtime/content.
	if ok && h.writable {
		fsys.triggerUpdate(name)
	}
	return 0
}

func (fsys *FileSystem) Read(name string, buff []byte, ofst int64, fh uint64) int {
	h, ok := fsys.handle(fh)
	if !ok {
		return -fuse.EBADF
	}

	if !h.writable {
		if data, ok := fsys.contentCache.Get(h.name); ok {
			n := serveCached(buff, data, ofst)
			fsys.recordRead(h, n)
			return n
		}
		if !h.preloadDone.Load() {
			// Mark before loading (under h.mu, so concurrent readers on
			// this handle queue instead of all hitting the server).
			h.mu.Lock()
			if !h.preloadDone.Load() {
				h.preloadDone.Store(true)
				_ = fsys.preload(h)
			}
			h.mu.Unlock()
			if data, ok := fsys.contentCache.Get(h.name); ok {
				n := serveCached(buff, data, ofst)
				fsys.recordRead(h, n)
				return n
			}
		}
	}

	h.mu.Lock()
	n, err := h.file.ReadAt(buff, ofst)
	h.mu.Unlock()
	if err != nil && !errors.Is(err, io.EOF) {
		return errno(err)
	}
	fsys.recordRead(h, n)
	return n
}

func serveCached(buff, data []byte, ofst int64) int {
	if ofst < 0 {
		return -fuse.EINVAL
	}
	if ofst >= int64(len(data)) {
		return 0
	}
	return copy(buff, data[ofst:])
}

// preload downloads a small file whole into the content cache, so the
// many small reads Explorer/WinFsp issue become memory copies instead of
// one server round-trip each. Files above contentMaxFile, and any file
// whose size changes mid-load, are left uncached and read on demand.
// Caller must hold h.mu.
func (fsys *FileSystem) preload(h *openFile) error {
	info, err := h.file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if size > contentMaxFile {
		return nil
	}
	data := make([]byte, 0, size)
	chunk := make([]byte, 256<<10)
	for offset := int64(0); offset < size; {
		n, err := h.file.ReadAt(chunk, offset)
		if n > 0 {
			data = append(data, chunk[:n]...)
			offset += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		if n == 0 {
			break
		}
	}
	if int64(len(data)) != size {
		return nil // changed under us; do not cache a torn copy
	}
	fsys.contentCache.Put(h.name, data)
	return nil
}

func (fsys *FileSystem) Write(name string, buff []byte, ofst int64, fh uint64) int {
	h, ok := fsys.handle(fh)
	if !ok {
		return -fuse.EBADF
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.append {
		// SFTP has no append pflag; seek to the end and write
		// sequentially under the handle lock.
		if _, err := h.file.Seek(0, io.SeekEnd); err != nil {
			return errno(err)
		}
		n, err := h.file.Write(buff)
		if err != nil {
			return errno(err)
		}
		fsys.contentCache.Erase(h.name)
		fsys.recordWrite(h, n)
		return n
	}

	n, err := h.file.WriteAt(buff, ofst)
	if err != nil {
		return errno(err)
	}
	fsys.contentCache.Erase(h.name)
	fsys.recordWrite(h, n)
	return n
}

func (fsys *FileSystem) Truncate(name string, size int64, fh uint64) int {
	var err error
	if fh != 0 {
		if h, ok := fsys.handle(fh); ok {
			err = h.file.Truncate(size)
		} else {
			return -fuse.EBADF
		}
	} else {
		err = fsys.sftp.Truncate(fsys.remotePath(name), size)
	}
	if err != nil {
		return errno(err)
	}
	slog.Info(fmt.Sprintf("~ truncate %s (%s)", name, FormatBytes(size)))
	fsys.triggerUpdate(name)
	return 0
}

func (fsys *FileSystem) Flush(name string, fh uint64) int {
	return 0
}

func (fsys *FileSystem) Fsync(name string, datasync bool, fh uint64) int {
	// SFTP v3 has no fsync; the server commits writes as they arrive.
	return 0
}

func (fsys *FileSystem) Unlink(name string) int {
	if err := fsys.sftp.Remove(fsys.remotePath(name)); err != nil {
		return errno(err)
	}
	slog.Info("× delete " + name)
	fsys.triggerUpdate(name)
	return 0
}

func (fsys *FileSystem) Rmdir(name string) int {
	if err := fsys.sftp.RemoveDirectory(fsys.remotePath(name)); err != nil {
		return errno(err)
	}
	slog.Info("× rmdir " + name)
	fsys.triggerUpdate(name)
	return 0
}

func (fsys *FileSystem) Mkdir(name string, mode uint32) int {
	if err := fsys.sftp.Mkdir(fsys.remotePath(name)); err != nil {
		return errno(err)
	}
	if mode != 0 {
		_ = fsys.sftp.Chmod(fsys.remotePath(name), fs.FileMode(mode).Perm())
	}
	slog.Info("+ mkdir " + name)
	fsys.triggerUpdate(name)
	return 0
}

func (fsys *FileSystem) Rename(oldName string, newName string) int {
	oldRemote := fsys.remotePath(oldName)
	newRemote := fsys.remotePath(newName)
	// FUSE rename replaces the destination; plain SFTP rename refuses to
	// overwrite on OpenSSH, so use the posix-rename extension and fall
	// back to removing the target first.
	if err := fsys.sftp.PosixRename(oldRemote, newRemote); err != nil {
		if errno(err) == -fuse.EIO {
			_ = fsys.sftp.Remove(newRemote)
			if err2 := fsys.sftp.Rename(oldRemote, newRemote); err2 != nil {
				return errno(err2)
			}
		} else {
			return errno(err)
		}
	}
	// A renamed directory moves a whole subtree of cached paths with it;
	// the only safe invalidation is to drop the caches and let them
	// refill (renames are rare compared to reads).
	slog.Info(fmt.Sprintf("→ rename %s → %s", oldName, newName))
	fsys.purgeCaches()
	fsys.triggerUpdate(oldName)
	fsys.triggerUpdate(newName)
	return 0
}

func (fsys *FileSystem) Link(oldName string, newName string) int {
	if err := fsys.sftp.Link(fsys.remotePath(oldName), fsys.remotePath(newName)); err != nil {
		return errno(err)
	}
	slog.Info(fmt.Sprintf("+ link %s → %s", oldName, newName))
	fsys.triggerUpdate(newName)
	return 0
}

func (fsys *FileSystem) Symlink(target string, newName string) int {
	// pkg/sftp takes (target, linkpath) in this order, unlike unix.
	if err := fsys.sftp.Symlink(target, fsys.remotePath(newName)); err != nil {
		return errno(err)
	}
	slog.Info(fmt.Sprintf("+ symlink %s → %s", newName, target))
	fsys.triggerUpdate(newName)
	return 0
}

func (fsys *FileSystem) Readlink(name string) (int, string) {
	target, err := fsys.sftp.ReadLink(fsys.remotePath(name))
	if err != nil {
		return errno(err), ""
	}
	return 0, target
}

func (fsys *FileSystem) Statfs(name string, stat *fuse.Statfs_t) int {
	vfs, err := fsys.sftp.StatVFS(fsys.remotePath(name))
	if err != nil || vfs == nil {
		// The statvfs extension is optional; report a plausible
		// fallback rather than failing the mount/stat call outright.
		const blockSize = 4096
		stat.Bsize = blockSize
		stat.Frsize = blockSize
		stat.Blocks = (256 << 30) / blockSize
		stat.Bfree = stat.Blocks / 2
		stat.Bavail = stat.Bfree
		stat.Files = 1 << 32
		stat.Ffree = 1 << 31
		stat.Favail = 1 << 31
		stat.Namemax = 255
		return 0
	}

	stat.Bsize = vfs.Bsize
	stat.Frsize = vfs.Frsize
	stat.Blocks = vfs.Blocks
	stat.Bfree = vfs.Bfree
	stat.Bavail = vfs.Bavail
	stat.Files = vfs.Files
	stat.Ffree = vfs.Ffree
	stat.Favail = vfs.Favail
	stat.Namemax = vfs.Namemax
	if stat.Namemax == 0 {
		stat.Namemax = 255
	}
	return 0
}

func (fsys *FileSystem) Utimens(name string, tmsp []fuse.Timespec) int {
	if len(tmsp) < 2 {
		return 0
	}
	now := time.Now()
	mtime := tmsp[1].Time()
	atime := tmsp[0].Time()
	if tmsp[1].Nsec == fuse.UTIME_NOW || tmsp[1].Sec == fuse.UTIME_NOW {
		mtime = now
	}
	if tmsp[0].Nsec == fuse.UTIME_NOW || tmsp[0].Sec == fuse.UTIME_NOW {
		atime = now
	}
	if err := fsys.sftp.Chtimes(fsys.remotePath(name), atime, mtime); err != nil {
		return errno(err)
	}
	fsys.triggerUpdate(name)
	return 0
}

func (fsys *FileSystem) Chmod(name string, mode uint32) int {
	if err := fsys.sftp.Chmod(fsys.remotePath(name), fs.FileMode(mode).Perm()); err != nil {
		return errno(err)
	}
	fsys.triggerUpdate(name)
	return 0
}

func (fsys *FileSystem) Chown(name string, uid uint32, gid uint32) int {
	// SFTP v3 cannot change ownership portably; the server enforces
	// access for the logged-in SSH user.
	return 0
}

func (fsys *FileSystem) Access(name string, mask uint32) int {
	return 0
}
