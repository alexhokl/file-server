package handler

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"strings"
	"syscall"

	"github.com/alexhokl/helper/inthelper"
	"github.com/gliderlabs/ssh"
	"github.com/pkg/sftp"
)

const defaultFileWritePermission = 0600
const defaultFileReadPermission = 0400
const defaultDirectoryPermission = 0700

// SFTP file attribute flags (SSH_FILEXFER_ATTR_*), set on Request.Flags for
// Setstat requests. Unexported in pkg/sftp, so redeclared here.
const (
	sshFileXferAttrSize        = 0x00000001
	sshFileXferAttrUidGid      = 0x00000002
	sshFileXferAttrPermissions = 0x00000004
	sshFileXferAttrAcmodtime   = 0x00000008
)

// errInvalidUsername is returned when a username cannot be used as a single
// directory name beneath the users directory.
var errInvalidUsername = errors.New("username is not a valid directory name")

// GetFileSystemRequestHandler returns an SFTP session handler serving each user
// a directory beneath pathUsersDirectory.
//
// The users directory is opened once as an *os.Root, and every session derives
// its own root from it. Containment therefore does not depend on string
// manipulation, on the username being well formed, or on pkg/sftp having
// already cleaned the requested path.
func GetFileSystemRequestHandler(pathUsersDirectory string) (func(ssh.Session), error) {
	usersRoot, err := os.OpenRoot(pathUsersDirectory)
	if err != nil {
		return nil, fmt.Errorf("unable to open users directory [%s]: %w", pathUsersDirectory, err)
	}

	return func(sess ssh.Session) {
		username := sess.User()
		logger := slog.With(
			slog.String("user", username),
			slog.String("remote", sess.RemoteAddr().String()),
			slog.String("local", sess.LocalAddr().String()),
		)
		logger.Info("file session started")

		// Rejected explicitly so the failure is legible. os.Root would refuse
		// these anyway, but with an error about escaping paths.
		if err := validateUsername(username); err != nil {
			logger.Error(
				"unable to open user directory",
				slog.String("error", err.Error()),
			)
			return
		}

		if err := usersRoot.Mkdir(username, defaultDirectoryPermission); err != nil && !errors.Is(err, fs.ErrExist) {
			logger.Error(
				"unable to create user directory",
				slog.String("error", err.Error()),
			)
			return
		}

		userRoot, err := usersRoot.OpenRoot(username)
		if err != nil {
			logger.Error(
				"unable to open user directory",
				slog.String("error", err.Error()),
			)
			return
		}
		defer func() {
			if err := userRoot.Close(); err != nil {
				logger.Error(
					"unable to close user directory",
					slog.String("error", err.Error()),
				)
			}
		}()

		requestHandler := getFileSystemRequestHandler(username, userRoot)

		serverOptions := []sftp.RequestServerOption{}
		server := sftp.NewRequestServer(
			sess,
			requestHandler,
			serverOptions...,
		)
		if err := server.Serve(); err == io.EOF {
			if err := server.Close(); err != nil {
				logger.Error(
					"unable to close server",
					slog.String("error", err.Error()),
				)
			}
			logger.Info("sftp client exited session.")
		} else if err != nil {
			logger.Error(
				"sftp server completed with error",
				slog.String("error", err.Error()),
			)
		}
		logger.Info("file session completed")
	}, nil
}

// validateUsername reports whether a username can be used as a single
// directory name directly beneath the users directory.
func validateUsername(username string) error {
	if username == "" || username == "." || username == ".." {
		return fmt.Errorf("%w: %q", errInvalidUsername, username)
	}
	if strings.ContainsAny(username, `/\`) || strings.ContainsRune(username, 0) {
		return fmt.Errorf("%w: %q", errInvalidUsername, username)
	}
	return nil
}

// toRootRelative converts a path supplied by an SFTP client into a path
// relative to the user's root.
//
// Every request path is treated as absolute within that root, so cleaning
// collapses any ".." that would otherwise climb out: "/a/../../b" becomes "b".
// This is deliberately independent of pkg/sftp, which performs a similar
// cleaning of its own; if either changes, os.Root still refuses to resolve
// outside the root.
func toRootRelative(requestPath string) string {
	relative := strings.TrimPrefix(path.Clean("/"+requestPath), "/")
	if relative == "" {
		return "."
	}
	return relative
}

func getFileSystemRequestHandler(username string, root *os.Root) sftp.Handlers {
	baseHandler := &FileSystemRequestHandler{
		root:     root,
		username: username,
	}
	return sftp.Handlers{
		FileGet:  baseHandler,
		FilePut:  baseHandler,
		FileCmd:  baseHandler,
		FileList: baseHandler,
	}
}

type FileSystemRequestHandler struct {
	root     *os.Root
	username string
}

func (h *FileSystemRequestHandler) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	dumpRequest(h, r)

	switch r.Method {
	case "Get":
		flags := r.Pflags()
		if !flags.Read {
			return nil, os.ErrInvalid
		}
		name := toRootRelative(r.Filepath)
		logger := slog.With(
			slog.String("path", name),
		)
		// The file is opened once and the handle is held for the lifetime of
		// the request. The request server closes it through the io.Closer
		// implementation once the client sends CLOSE.
		file, err := h.root.OpenFile(name, getFileFlags(flags), defaultFileReadPermission)
		if err != nil {
			return nil, err
		}
		logger.Info("get")
		return &FileSystemReader{file: file}, nil
	default:
		slog.Warn(
			"unsupported method",
			slog.String("method", r.Method),
		)
		return nil, os.ErrInvalid
	}
}

func (h *FileSystemRequestHandler) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	dumpRequest(h, r)

	switch r.Method {
	case "Put":
		flags := r.Pflags()
		if !flags.Write {
			return nil, os.ErrInvalid
		}
		name := toRootRelative(r.Filepath)
		slog.Info(
			"put",
			slog.String("path", name),
		)
		filePermission := getWritePermission(r)
		// The file is opened once, so O_CREATE, O_TRUNC and O_EXCL are applied
		// exactly once per transfer. Reopening it per WriteAt would re-truncate
		// the file on every packet and destroy all but the last chunk of any
		// upload larger than one packet.
		file, err := h.root.OpenFile(name, getFileFlags(flags), filePermission)
		if err != nil {
			return nil, err
		}
		return &FileSystemWriter{file: file}, nil
	default:
		return nil, os.ErrInvalid
	}
}

// OpenFile serves handles opened for both reading and writing. pkg/sftp only
// calls it when the pflags carry both Read and Write, so the resulting handle
// is always O_RDWR. Without this method the request server would silently
// degrade the open to write-only and fail any read on the handle.
func (h *FileSystemRequestHandler) OpenFile(r *sftp.Request) (sftp.WriterAtReaderAt, error) {
	dumpRequest(h, r)
	name := toRootRelative(r.Filepath)
	slog.Info(
		"open",
		slog.String("path", name),
	)
	file, err := h.root.OpenFile(name, getFileFlags(r.Pflags()), getWritePermission(r))
	if err != nil {
		return nil, err
	}
	return &FileSystemReadWriter{file: file}, nil
}

func (h *FileSystemRequestHandler) Filecmd(r *sftp.Request) error {
	dumpRequest(h, r)

	switch r.Method {

	case "Setstat":
		name := toRootRelative(r.Filepath)
		logger := slog.With(
			slog.String("path", name),
		)
		logger.Info("Setstat")
		attrFlags := r.AttrFlags()
		// Checked before anything is applied, so a rejection never leaves
		// attributes half-set.
		if attrFlags.UidGid {
			return fmt.Errorf("setting file ownership is not supported")
		}
		if attrFlags.Size {
			fileSize, err := getFileSize(r)
			if err != nil {
				return fmt.Errorf("invalid file size: %w", err)
			}
			// Opened for writing: ftruncate requires a writable descriptor
			// and fails with EINVAL on a read-only one. Only files are opened
			// here, so Setstat on a directory no longer fails with EISDIR.
			file, err := h.root.OpenFile(name, os.O_WRONLY, 0)
			if err != nil {
				return fmt.Errorf("unable to open file [%s]: %w", name, err)
			}
			// The handle is only used to truncate; a close error on it
			// carries no information about data loss, unlike the transfer
			// handles above.
			truncateErr := file.Truncate(fileSize)
			closeErr := file.Close()
			if truncateErr != nil {
				return fmt.Errorf("unable to truncate file [%s]: %w", name, truncateErr)
			}
			if closeErr != nil {
				return fmt.Errorf("unable to close file [%s]: %w", name, closeErr)
			}
			logger.Info(
				"Setstat",
				slog.Int64("size", fileSize),
			)
		}
		if attrFlags.Permissions {
			permissions := r.Attributes().FileMode().Perm()
			if err := h.root.Chmod(name, permissions); err != nil {
				return fmt.Errorf("unable to change permissions [%s]: %w", name, err)
			}
			logger.Info(
				"Setstat",
				slog.Uint64("permissions", uint64(permissions)),
			)
		}
		if attrFlags.Acmodtime {
			attributes := r.Attributes()
			// The protocol carries seconds; times before the epoch arrive as
			// pre-1970 values and are applied as such.
			if err := h.root.Chtimes(name, attributes.AccessTime(), attributes.ModTime()); err != nil {
				return fmt.Errorf("unable to change times [%s]: %w", name, err)
			}
			logger.Info(
				"Setstat",
				slog.Int64("mtime", attributes.ModTime().Unix()),
			)
		}
		return nil

	case "Rename":
		oldName := toRootRelative(r.Filepath)
		newName := toRootRelative(r.Target)
		logger := slog.With(
			slog.String("old_path", oldName),
			slog.String("new_path", newName),
		)
		logger.Info("Rename")
		oldInfo, err := h.root.Lstat(oldName)
		if err != nil {
			return os.ErrNotExist
		}
		// renameat(2) silently replaces an existing target, and os.Root offers
		// no no-replace variant. linkat fails with EEXIST when the target
		// exists, so for regular files link-then-unlink is an atomic
		// no-clobber rename. Directories cannot be hardlinked, so they keep
		// the checked rename; the race window there only affects a directory
		// rename racing a concurrent create of the same target name.
		if oldInfo.IsDir() {
			if _, err := h.root.Lstat(newName); err == nil {
				logger.Info("target file exists")
				return os.ErrExist
			}
			if err := h.root.Rename(oldName, newName); err != nil {
				return fmt.Errorf("unable to rename directory: %w", err)
			}
			return nil
		}
		if err := h.root.Link(oldName, newName); err != nil {
			return err
		}
		if err := h.root.Remove(oldName); err != nil {
			// The target is in place; the stale source is left behind and
			// reported. A retry removes it.
			return fmt.Errorf("unable to remove old name after rename: %w", err)
		}
		return nil

	case "Rmdir":
		name := toRootRelative(r.Filepath)
		logger := slog.With(
			slog.String("path", name),
		)
		logger.Info("Rmdir")
		info, err := h.root.Stat(name)
		if err != nil || !info.IsDir() {
			return os.ErrNotExist
		}
		// Remove only deletes empty directories, per SFTP RMDIR semantics;
		// the kernel rejects a populated one with ENOTEMPTY. It does not
		// follow symlinks, so os.Root containment is preserved.
		if err := h.root.Remove(name); err != nil {
			return fmt.Errorf("unable to remove directory: %w", err)
		}
		return nil

	case "Mkdir":
		name := toRootRelative(r.Filepath)
		logger := slog.With(
			slog.String("path", name),
		)
		logger.Info("Mkdir")
		if info, err := h.root.Stat(name); err == nil && info.IsDir() {
			return os.ErrExist
		}
		// Directories need traversable permissions by default; the file
		// default of 0600 would make them unreachable.
		directoryPermission := fs.FileMode(defaultDirectoryPermission)
		if r.AttrFlags().Permissions {
			// Perm() strips the SFTP type bits, which do not apply to mkdir.
			directoryPermission = r.Attributes().FileMode().Perm()
		}
		if err := h.root.Mkdir(name, directoryPermission); err != nil {
			return fmt.Errorf("unable to create directory: %w", err)
		}
		return nil

	case "Remove":
		name := toRootRelative(r.Filepath)
		logger := slog.With(
			slog.String("path", name),
		)
		logger.Info("Remove")
		// Lstat, so that a dangling symlink is still removable.
		if _, err := h.root.Lstat(name); err != nil {
			return os.ErrNotExist
		}
		if err := h.root.Remove(name); err != nil {
			return fmt.Errorf("unable to remove file: %w", err)
		}
		return nil

	case "Link", "Symlink", "PosixRename", "StatVFS":
		slog.Warn(
			"unsupported method",
			slog.String("method", r.Method),
		)
		return fmt.Errorf("unsupported")
	default:
		slog.Warn(
			"unsupported method",
			slog.String("method", r.Method),
		)
		return os.ErrInvalid
	}
}

func (h *FileSystemRequestHandler) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	dumpRequest(h, r)

	switch r.Method {

	case "List":
		name := toRootRelative(r.Filepath)
		logger := slog.With(
			slog.String("path", name),
		)
		logger.Info("List")
		info, err := h.root.Stat(name)
		if err != nil {
			// The error carries the real cause (no such file, permission
			// denied, ...) so the client receives the matching SFTP status.
			return nil, err
		}
		if !info.IsDir() {
			return nil, syscall.ENOTDIR
		}
		directory, err := h.root.Open(name)
		if err != nil {
			return nil, fmt.Errorf("unable to open directory: %w", err)
		}
		defer func() { _ = directory.Close() }()
		directoryEntries, err := directory.ReadDir(-1)
		if err != nil {
			return nil, fmt.Errorf("unable to read directory: %w", err)
		}
		var files []os.FileInfo
		for _, directoryEntry := range directoryEntries {
			f, err := directoryEntry.Info()
			if err != nil {
				return nil, fmt.Errorf("unable to get file info [%s]: %w", directoryEntry.Name(), err)
			}
			files = append(files, f)
		}
		return FileSystemLister(files), nil

	case "Stat":
		name := toRootRelative(r.Filepath)
		slog.Info(
			"stat",
			slog.String("path", name),
		)
		fileInfo, err := h.root.Stat(name)
		if err != nil {
			return nil, err
		}
		return FileSystemLister{fileInfo}, nil
	case "Lstat", "Readlink":
		slog.Warn(
			"unsupported method",
			slog.String("method", r.Method),
		)
		return nil, fmt.Errorf("unsupported")
	default:
		slog.Warn(
			"unsupported method",
			slog.String("method", r.Method),
		)
		return nil, os.ErrInvalid
	}
}

// FileSystemReader reads from a file handle that stays open for the lifetime
// of an SFTP read request.
type FileSystemReader struct {
	file *os.File
}

func (r *FileSystemReader) ReadAt(bytes []byte, offset int64) (n int, err error) {
	if offset < 0 {
		return 0, fmt.Errorf("offset cannot be negative")
	}

	return r.file.ReadAt(bytes, offset)
}

// Close releases the underlying file handle. The request server calls this
// through an io.Closer type assertion when the client closes the handle.
func (r *FileSystemReader) Close() error {
	return r.file.Close()
}

// FileSystemWriter writes to a file handle that stays open for the lifetime of
// an SFTP write request.
type FileSystemWriter struct {
	file *os.File
}

func (w *FileSystemWriter) WriteAt(bytes []byte, offset int64) (n int, err error) {
	if offset < 0 {
		return 0, fmt.Errorf("offset cannot be negative")
	}

	return w.file.WriteAt(bytes, offset)
}

// Close releases the underlying file handle. The request server calls this
// through an io.Closer type assertion and reports any error to the client as
// the result of the CLOSE request, so write-back failures are not lost.
func (w *FileSystemWriter) Close() error {
	return w.file.Close()
}

// FileSystemReadWriter reads and writes through one file handle that stays
// open for the lifetime of an SFTP open request with read and write pflags.
// It deliberately holds a single *os.File rather than composing a reader and
// a writer, which would close the same descriptor twice.
type FileSystemReadWriter struct {
	file *os.File
}

func (rw *FileSystemReadWriter) ReadAt(bytes []byte, offset int64) (n int, err error) {
	if offset < 0 {
		return 0, fmt.Errorf("offset cannot be negative")
	}

	return rw.file.ReadAt(bytes, offset)
}

func (rw *FileSystemReadWriter) WriteAt(bytes []byte, offset int64) (n int, err error) {
	if offset < 0 {
		return 0, fmt.Errorf("offset cannot be negative")
	}

	return rw.file.WriteAt(bytes, offset)
}

// Close releases the underlying file handle. The request server calls this
// through an io.Closer type assertion when the client closes the handle.
func (rw *FileSystemReadWriter) Close() error {
	return rw.file.Close()
}

type FileSystemLister []os.FileInfo

func (f FileSystemLister) ListAt(ls []os.FileInfo, offset int64) (int, error) {
	var n int
	if offset >= int64(len(f)) {
		return 0, io.EOF
	}
	n = copy(ls, f[offset:])
	if n < len(ls) {
		return n, io.EOF
	}
	return n, nil
}

func getFileFlags(flags sftp.FileOpenFlags) int {
	var fileFlags int
	switch {
	case flags.Read && flags.Write:
		// O_RDONLY is zero, so combining it with O_WRONLY would silently yield
		// a write-only handle.
		fileFlags |= os.O_RDWR
	case flags.Write:
		fileFlags |= os.O_WRONLY
	default:
		fileFlags |= os.O_RDONLY
	}
	// O_APPEND is deliberately not translated. It conflicts with WriteAt: the
	// kernel forces every write to end-of-file and ignores the supplied
	// offset, which corrupts transfers that arrive out of order.
	if flags.Creat {
		fileFlags |= os.O_CREATE
	}
	if flags.Trunc {
		fileFlags |= os.O_TRUNC
	}
	if flags.Excl {
		fileFlags |= os.O_EXCL
	}
	return fileFlags
}

// getFileSize returns the size attribute of r, or 0 if it carries none. The
// SFTP size is a uint64, so a value beyond the range of int64 is an error.
func getFileSize(r *sftp.Request) (int64, error) {
	if r.AttrFlags().Size {
		return inthelper.ToInt64(r.Attributes().Size)
	}
	return 0, nil
}

func getWritePermission(r *sftp.Request) os.FileMode {
	if !r.AttrFlags().Permissions {
		return defaultFileWritePermission
	}
	return r.Attributes().FileMode()
}

func dumpRequest(h *FileSystemRequestHandler, r *sftp.Request) {
	slog.Info(
		"request",
		slog.String("path", r.Filepath),
		slog.String("method", r.Method),
		slog.Group(
			"flags",
			slog.Bool("is_read", r.Pflags().Read),
			slog.Bool("is_write", r.Pflags().Write),
			slog.Bool("is_append", r.Pflags().Append),
			slog.Bool("is_creat", r.Pflags().Creat),
			slog.Bool("is_trunc", r.Pflags().Trunc),
			slog.Bool("is_excl", r.Pflags().Excl),
		),
		slog.Group(
			"attributes",
			slog.Bool("uid_gid", r.AttrFlags().UidGid),
			slog.Bool("acmodtime", r.AttrFlags().Acmodtime),
			slog.Bool("permissions", r.AttrFlags().Permissions),
			slog.Bool("size", r.AttrFlags().Size),
		),
		slog.Group(
			"handler",
			slog.String("directory", h.root.Name()),
			slog.String("username", h.username),
		),
	)
}
