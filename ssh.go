package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// SSHConfig holds SSH tunnel configuration.
type SSHConfig struct {
	Host                  string
	Port                  string
	User                  string
	Password              string
	PrivateKeyPath        string
	KeyPassphrase         string
	KnownHostsPath        string
	InsecureIgnoreHostKey bool
	RemoteAddr            string
}

// SSHTunnel represents an active local TCP forwarder over an SSH connection.
type SSHTunnel struct {
	client    *ssh.Client
	listener  net.Listener
	LocalAddr string
}

// Enabled reports whether SSH tunneling is configured.
func (c SSHConfig) Enabled() bool {
	return strings.TrimSpace(c.Host) != ""
}

// Close shuts down the local listener and underlying SSH connection.
func (t *SSHTunnel) Close() {
	if t == nil {
		return
	}
	if t.listener != nil {
		_ = t.listener.Close()
	}
	if t.client != nil {
		_ = t.client.Close()
	}
}

func loadSSHConfigFromEnv() SSHConfig {
	port := strings.TrimSpace(os.Getenv("SSH_PORT"))
	if port == "" {
		port = "22"
	}
	return SSHConfig{
		Host:                  strings.TrimSpace(os.Getenv("SSH_HOST")),
		Port:                  port,
		User:                  strings.TrimSpace(os.Getenv("SSH_USER")),
		Password:              os.Getenv("SSH_PASSWORD"),
		PrivateKeyPath:        strings.TrimSpace(os.Getenv("SSH_PRIVATE_KEY")),
		KeyPassphrase:         os.Getenv("SSH_KEY_PASSPHRASE"),
		KnownHostsPath:        strings.TrimSpace(os.Getenv("SSH_KNOWN_HOSTS")),
		InsecureIgnoreHostKey: parseBoolEnv("SSH_INSECURE_IGNORE_HOST_KEY", false),
		RemoteAddr:            strings.TrimSpace(os.Getenv("SSH_REMOTE_ADDR")),
	}
}

// startSSHTunnel establishes an SSH connection and starts a local TCP forwarder
// targeting the remote database address derived from SSH_REMOTE_ADDR or dsn.
// It returns the active tunnel and a rewritten DSN pointing at the local tunnel port.
func startSSHTunnel(cfg SSHConfig, driver, dsn string) (*SSHTunnel, string, error) {
	if cfg.User == "" {
		return nil, "", errors.New("SSH_USER is required when SSH_HOST is set")
	}

	authMethod, authType, err := buildSSHAuthMethod(cfg)
	if err != nil {
		return nil, "", err
	}

	hostKeyCallback, err := buildHostKeyCallback(cfg)
	if err != nil {
		return nil, "", err
	}

	remoteAddr := cfg.RemoteAddr
	if remoteAddr == "" {
		remoteAddr, err = extractDBAddr(driver, dsn)
		if err != nil {
			return nil, "", fmt.Errorf("failed to determine remote DB address from DB_DSN (set SSH_REMOTE_ADDR to override): %w", err)
		}
	}

	sshAddr := net.JoinHostPort(cfg.Host, cfg.Port)
	clientCfg := &ssh.ClientConfig{
		User:              cfg.User,
		Auth:              []ssh.AuthMethod{authMethod},
		HostKeyCallback:   hostKeyCallback,
		HostKeyAlgorithms: preferredHostKeyAlgorithms(hostKeyCallback, sshAddr),
		Timeout:           15 * time.Second,
	}

	client, err := ssh.Dial("tcp", sshAddr, clientCfg)
	if err != nil {
		return nil, "", fmt.Errorf("failed to connect to SSH server %s: %w", sshAddr, err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = client.Close()
		return nil, "", fmt.Errorf("failed to start local SSH tunnel listener: %w", err)
	}

	localAddr := listener.Addr().String()
	rewrittenDSN, err := rewriteDBDSN(driver, dsn, localAddr)
	if err != nil {
		_ = listener.Close()
		_ = client.Close()
		return nil, "", fmt.Errorf("failed to rewrite DB_DSN for SSH tunnel: %w", err)
	}

	tunnel := &SSHTunnel{
		client:    client,
		listener:  listener,
		LocalAddr: localAddr,
	}

	go tunnel.serve(remoteAddr)

	log.Printf("SSH tunnel established: %s -> %s (via %s@%s, auth=%s)", localAddr, remoteAddr, cfg.User, sshAddr, authType)
	return tunnel, rewrittenDSN, nil
}

func (t *SSHTunnel) serve(remoteAddr string) {
	for {
		localConn, err := t.listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("SSH tunnel accept error: %v", err)
			return
		}
		go t.forward(localConn, remoteAddr)
	}
}

func (t *SSHTunnel) forward(localConn net.Conn, remoteAddr string) {
	defer localConn.Close()

	remoteConn, err := t.client.Dial("tcp", remoteAddr)
	if err != nil {
		log.Printf("SSH tunnel remote dial error (%s): %v", remoteAddr, err)
		return
	}
	defer remoteConn.Close()

	done := make(chan struct{}, 2)
	pipe := func(dst io.Writer, src io.Reader) {
		_, _ = io.Copy(dst, src)
		done <- struct{}{}
	}
	go pipe(remoteConn, localConn)
	go pipe(localConn, remoteConn)
	<-done
}

func buildSSHAuthMethod(cfg SSHConfig) (ssh.AuthMethod, string, error) {
	if cfg.PrivateKeyPath != "" {
		keyPath, err := expandHomePath(cfg.PrivateKeyPath)
		if err != nil {
			return nil, "", fmt.Errorf("invalid SSH_PRIVATE_KEY path: %w", err)
		}
		keyBytes, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, "", fmt.Errorf("failed to read SSH_PRIVATE_KEY file %s: %w", keyPath, err)
		}

		var signer ssh.Signer
		if cfg.KeyPassphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(cfg.KeyPassphrase))
		} else {
			signer, err = ssh.ParsePrivateKey(keyBytes)
		}
		if err != nil {
			return nil, "", fmt.Errorf("failed to parse SSH private key %s: %w", keyPath, err)
		}
		return ssh.PublicKeys(signer), "private_key", nil
	}

	if cfg.Password != "" {
		return ssh.Password(cfg.Password), "password", nil
	}

	return nil, "", errors.New("either SSH_PRIVATE_KEY or SSH_PASSWORD is required when SSH_HOST is set")
}

func buildHostKeyCallback(cfg SSHConfig) (ssh.HostKeyCallback, error) {
	if cfg.InsecureIgnoreHostKey {
		log.Printf("Warning: SSH_INSECURE_IGNORE_HOST_KEY=true; SSH host key verification is disabled.")
		return ssh.InsecureIgnoreHostKey(), nil
	}

	if cfg.KnownHostsPath != "" {
		path, err := expandHomePath(cfg.KnownHostsPath)
		if err != nil {
			return nil, fmt.Errorf("invalid SSH_KNOWN_HOSTS path: %w", err)
		}
		cb, err := knownhosts.New(path)
		if err != nil {
			return nil, fmt.Errorf("failed to load SSH_KNOWN_HOSTS file %s: %w", path, err)
		}
		return cb, nil
	}

	home, err := os.UserHomeDir()
	if err == nil {
		defaultPath := filepath.Join(home, ".ssh", "known_hosts")
		if _, statErr := os.Stat(defaultPath); statErr == nil {
			cb, cbErr := knownhosts.New(defaultPath)
			if cbErr != nil {
				return nil, fmt.Errorf("failed to load default known_hosts file %s: %w", defaultPath, cbErr)
			}
			return cb, nil
		}
	}

	return nil, errors.New("SSH known_hosts file not found; set SSH_KNOWN_HOSTS or explicitly set SSH_INSECURE_IGNORE_HOST_KEY=true")
}

func preferredHostKeyAlgorithms(cb ssh.HostKeyCallback, sshAddr string) []string {
	if cb == nil {
		return nil
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil
	}
	dummyKey, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil
	}
	err = cb(sshAddr, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}, dummyKey)
	var keyErr *knownhosts.KeyError
	if !errors.As(err, &keyErr) || len(keyErr.Want) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(keyErr.Want))
	algos := make([]string, 0, len(keyErr.Want))
	for _, want := range keyErr.Want {
		if want.Key == nil {
			continue
		}
		t := want.Key.Type()
		if t != "" && !seen[t] {
			seen[t] = true
			algos = append(algos, t)
		}
	}
	if len(algos) == 0 {
		return nil
	}
	return algos
}

func expandHomePath(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

var (
	mysqlTCPRe = regexp.MustCompile(`tcp\(([^)]*)\)`)
	pgHostRe   = regexp.MustCompile(`(^|\s)host=('[^']*'|"[^"]*"|\S+)`)
	pgPortRe   = regexp.MustCompile(`(^|\s)port=('[^']*'|"[^"]*"|\S+)`)
)

func extractDBAddr(driver, dsn string) (string, error) {
	switch driver {
	case "mysql":
		m := mysqlTCPRe.FindStringSubmatch(dsn)
		if len(m) < 2 || strings.TrimSpace(m[1]) == "" {
			return "", errors.New("MySQL DSN does not contain a tcp(host:port) address")
		}
		return ensurePort(strings.TrimSpace(m[1]), "3306"), nil

	case "postgres":
		if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
			u, err := url.Parse(dsn)
			if err != nil {
				return "", err
			}
			if u.Host == "" {
				return "", errors.New("PostgreSQL URL DSN does not contain a host")
			}
			return ensurePort(u.Host, "5432"), nil
		}

		host := extractKVValue(pgHostRe, dsn)
		if host == "" {
			return "", errors.New("PostgreSQL DSN does not contain a host parameter")
		}
		port := extractKVValue(pgPortRe, dsn)
		if port == "" {
			port = "5432"
		}
		return net.JoinHostPort(host, port), nil

	default:
		return "", fmt.Errorf("unsupported driver %q for automatic SSH remote address extraction", driver)
	}
}

func rewriteDBDSN(driver, dsn, localAddr string) (string, error) {
	localHost, localPort, err := net.SplitHostPort(localAddr)
	if err != nil {
		return "", err
	}

	switch driver {
	case "mysql":
		if !mysqlTCPRe.MatchString(dsn) {
			return "", errors.New("MySQL DSN does not contain a tcp(host:port) address")
		}
		return mysqlTCPRe.ReplaceAllString(dsn, fmt.Sprintf("tcp(%s)", localAddr)), nil

	case "postgres":
		if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
			u, err := url.Parse(dsn)
			if err != nil {
				return "", err
			}
			u.Host = localAddr
			return u.String(), nil
		}

		out := dsn
		if pgHostRe.MatchString(out) {
			out = pgHostRe.ReplaceAllString(out, fmt.Sprintf("${1}host=%s", localHost))
		} else {
			out = fmt.Sprintf("%s host=%s", out, localHost)
		}
		if pgPortRe.MatchString(out) {
			out = pgPortRe.ReplaceAllString(out, fmt.Sprintf("${1}port=%s", localPort))
		} else {
			out = fmt.Sprintf("%s port=%s", out, localPort)
		}
		return strings.TrimSpace(out), nil

	default:
		return "", fmt.Errorf("unsupported driver %q for DSN rewrite", driver)
	}
}

func ensurePort(hostPort, defaultPort string) string {
	if _, _, err := net.SplitHostPort(hostPort); err == nil {
		return hostPort
	}
	return net.JoinHostPort(hostPort, defaultPort)
}

func extractKVValue(re *regexp.Regexp, dsn string) string {
	m := re.FindStringSubmatch(dsn)
	if len(m) < 3 {
		return ""
	}
	return strings.Trim(m[2], `'"`)
}
