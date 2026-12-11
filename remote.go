package main

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"strconv"
	"sync"
	"time"

	"github.com/davidmz/go-pageant"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// session is one SSH connection with its SFTP channel. When anything on it
// fails, it is closed and thrown away; the connection loop makes a new one.
type session struct {
	ssh  *ssh.Client
	sftp *sftp.Client
	dead chan struct{}
	once sync.Once

	mu     sync.Mutex
	reason error

	dirs sync.Map // remote folders known to exist on this connection

	// The remote folder with server symlinks resolved, for the delete guard.
	// rootFor is the RemoteDir that realRoot was resolved from.
	rootMu   sync.Mutex
	rootFor  string
	realRoot string
}

func dial(cfg *Config) (*session, error) {
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))

	hostKeys, err := knownhosts.New(cfg.KnownHosts)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", cfg.KnownHosts, err)
	}
	algos, err := hostKeyAlgorithms(hostKeys, addr)
	if err != nil {
		return nil, err
	}
	if !pageant.Available() {
		return nil, errors.New("Pageant is not running")
	}
	agent := pageant.New()

	conf := &ssh.ClientConfig{
		User:              cfg.User,
		Auth:              []ssh.AuthMethod{ssh.PublicKeysCallback(agent.Signers)},
		HostKeyCallback:   hostKeys,
		HostKeyAlgorithms: algos,
		Timeout:           15 * time.Second,
	}

	conn, err := net.DialTimeout("tcp", addr, 15*time.Second)
	if err != nil {
		return nil, err
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		tcp.SetKeepAlive(true)
		tcp.SetKeepAlivePeriod(15 * time.Second)
	}
	// ClientConfig.Timeout covers only the TCP dial, so bound the handshake too.
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, conf)
	if err != nil {
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	client := ssh.NewClient(c, chans, reqs)

	sc, err := sftp.NewClient(client, sftp.UseConcurrentWrites(true))
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("sftp: %w", err)
	}

	s := &session{ssh: client, sftp: sc, dead: make(chan struct{})}
	go func() {
		err := client.Wait()
		if err == nil {
			err = errors.New("connection closed")
		}
		s.fail(err)
	}()
	return s, nil
}

// hostKeyAlgorithms asks for the host key types that known_hosts has for the
// host. Without this the server can offer a key type that known_hosts does not
// list, and the check fails even though the host is known.
func hostKeyAlgorithms(cb ssh.HostKeyCallback, addr string) ([]string, error) {
	probe, _ := ssh.NewPublicKey(ed25519.PublicKey(make([]byte, ed25519.PublicKeySize)))
	err := cb(addr, &net.TCPAddr{IP: net.IPv4zero, Port: 22}, probe)
	var keyErr *knownhosts.KeyError
	if !errors.As(err, &keyErr) || len(keyErr.Want) == 0 {
		return nil, fmt.Errorf("%s is not in known_hosts; connect once with ssh to add it", addr)
	}
	var algos []string
	for _, want := range keyErr.Want {
		switch want.Key.Type() {
		case ssh.KeyAlgoRSA:
			algos = append(algos, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
		default:
			algos = append(algos, want.Key.Type())
		}
	}
	return algos, nil
}

func (s *session) fail(err error) {
	s.once.Do(func() {
		s.mu.Lock()
		s.reason = err
		s.mu.Unlock()
		close(s.dead)
		s.sftp.Close()
		s.ssh.Close()
	})
}

func (s *session) isDead() bool {
	select {
	case <-s.dead:
		return true
	default:
		return false
	}
}

func (s *session) failReason() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

// keepalive detects a dead server. A plain TCP connection can stay "open" for
// minutes after the server is gone, and every SFTP call would hang until then.
func (s *session) keepalive(interval, timeout time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.dead:
			return
		case <-ticker.C:
		}
		reply := make(chan error, 1)
		go func() {
			_, _, err := s.ssh.SendRequest("keepalive@openssh.com", true, nil)
			reply <- err
		}()
		select {
		case err := <-reply:
			if err != nil {
				s.fail(err)
				return
			}
		case <-time.After(timeout):
			s.fail(fmt.Errorf("no reply from server for %s", timeout))
			return
		case <-s.dead:
			return
		}
	}
}

func (s *session) ensureDir(dir string) error {
	if _, ok := s.dirs.Load(dir); ok {
		return nil
	}
	if err := s.sftp.MkdirAll(dir); err != nil {
		return err
	}
	s.dirs.Store(dir, true)
	return nil
}

// localError marks a failure on the local side, so it is not mistaken for a
// lost connection.
type localError struct{ err error }

func (e localError) Error() string { return "local: " + e.err.Error() }
func (e localError) Unwrap() error { return e.err }

// fileProblem is a problem with one remote path that devsync found itself,
// not an error from the server.
type fileProblem string

func (e fileProblem) Error() string { return string(e) }

// ensureSymlink creates remote as a symlink to target when nothing is there.
// An existing symlink is left as it is, whatever its target.
func (s *session) ensureSymlink(remote, target string) (bool, error) {
	fi, err := s.sftp.Lstat(remote)
	if err == nil {
		if fi.Mode()&os.ModeSymlink == 0 {
			return false, fileProblem("git has a symlink here, but the server has a regular file or folder; not changed")
		}
		return false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := s.ensureDir(path.Dir(remote)); err != nil {
		return false, err
	}
	if err := s.sftp.Symlink(target, remote); err != nil {
		return false, err
	}
	return true, nil
}

// execMode returns mode with x added wherever r is set (644 -> 755,
// 664 -> 775), the same way git applies 100755 on checkout.
func execMode(mode os.FileMode) os.FileMode {
	keep := mode & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	return keep | (mode&0o444)>>2
}

// addExec sets x on the remote file when it is missing. It returns true when
// the mode changed.
func (s *session) addExec(remote string, mode os.FileMode) (bool, error) {
	if mode&os.ModeSymlink != 0 {
		return false, nil
	}
	want := execMode(mode)
	if want == mode&(os.ModePerm|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) {
		return false, nil
	}
	return true, s.sftp.Chmod(remote, want)
}

// upload writes the file in place, like WinSCP does for small files. Writing
// in place keeps the owner, group, mode and any symlink of the remote file.
// If the connection drops partway, the file stays in the queue and is sent
// again in full after the reconnect. When exec is true, x is added to the
// remote mode if missing; the return value says whether it was.
//
// The local file is read whole and closed before the SFTP write. Go opens
// files on Windows without FILE_SHARE_DELETE, so a handle held during the
// transfer makes an IDE safe-write rename or a git checkout of that file fail.
func (s *session) upload(local, remote string, text, exec bool, mtime time.Time, preserveTime bool, progress func(int64)) (bool, error) {
	if err := s.ensureDir(path.Dir(remote)); err != nil {
		return false, err
	}
	data, err := os.ReadFile(local)
	if err != nil {
		return false, localError{err}
	}
	if text {
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	}

	rf, err := s.sftp.OpenFile(remote, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return false, err
	}
	cr := &countingReader{r: bytes.NewReader(data), size: int64(len(data)), progress: progress}
	_, err = rf.ReadFrom(cr)
	if cerr := rf.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		progress(-cr.n)
		return false, err
	}
	if preserveTime {
		if err := s.sftp.Chtimes(remote, mtime, mtime); err != nil {
			return false, err
		}
	}
	if !exec {
		return false, nil
	}
	fi, err := s.sftp.Stat(remote)
	if err != nil {
		return false, err
	}
	return s.addExec(remote, fi.Mode())
}

// countingReader reports progress. Size lets sftp use concurrent writes.
type countingReader struct {
	r        io.Reader
	size     int64
	n        int64
	progress func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n += int64(n)
		c.progress(int64(n))
	}
	if err != nil && err != io.EOF {
		err = localError{err}
	}
	return n, err
}

func (c *countingReader) Size() int64 { return c.size }

// isFileError separates errors about one file (permission denied, no such
// folder, a folder where a file should be) from a lost connection. Anything
// unknown counts as a lost connection, so the session is rebuilt.
func isFileError(s *session, err error) bool {
	if s.isDead() {
		return false
	}
	var le localError
	if errors.As(err, &le) {
		return true
	}
	var fp fileProblem
	if errors.As(err, &fp) {
		return true
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return true
	}
	var se *sftp.StatusError
	if errors.As(err, &se) {
		code := se.FxCode()
		return code != sftp.ErrSSHFxConnectionLost && code != sftp.ErrSSHFxNoConnection
	}
	return false
}
