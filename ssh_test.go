package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestExtractDBAddr(t *testing.T) {
	tests := []struct {
		name    string
		driver  string
		dsn     string
		want    string
		wantErr bool
	}{
		{
			name:   "mysql with port",
			driver: "mysql",
			dsn:    "root:secret@tcp(db.internal:3307)/myapp?parseTime=true",
			want:   "db.internal:3307",
		},
		{
			name:   "mysql default port",
			driver: "mysql",
			dsn:    "root:secret@tcp(db.internal)/myapp",
			want:   "db.internal:3306",
		},
		{
			name:   "postgres url with port",
			driver: "postgres",
			dsn:    "postgres://app:secret@127.0.0.1:5433/koda?sslmode=disable",
			want:   "127.0.0.1:5433",
		},
		{
			name:   "postgres url default port",
			driver: "postgres",
			dsn:    "postgresql://app:secret@db.internal/koda",
			want:   "db.internal:5432",
		},
		{
			name:   "postgres kv with port",
			driver: "postgres",
			dsn:    "host=db.internal port=5434 user=app password=secret dbname=koda sslmode=disable",
			want:   "db.internal:5434",
		},
		{
			name:   "postgres kv default port",
			driver: "postgres",
			dsn:    "host='db.internal' user=app password=secret dbname=koda",
			want:   "db.internal:5432",
		},
		{
			name:    "mysql missing tcp",
			driver:  "mysql",
			dsn:     "root:secret@unix(/tmp/mysql.sock)/myapp",
			wantErr: true,
		},
		{
			name:    "postgres kv missing host",
			driver:  "postgres",
			dsn:     "port=5432 user=app dbname=koda",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := extractDBAddr(tc.driver, tc.dsn)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (addr=%q)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRewriteDBDSN(t *testing.T) {
	tests := []struct {
		name      string
		driver    string
		dsn       string
		localAddr string
		want      string
	}{
		{
			name:      "mysql",
			driver:    "mysql",
			dsn:       "root:secret@tcp(10.0.0.5:3306)/myapp?parseTime=true",
			localAddr: "127.0.0.1:41234",
			want:      "root:secret@tcp(127.0.0.1:41234)/myapp?parseTime=true",
		},
		{
			name:      "postgres url",
			driver:    "postgres",
			dsn:       "postgres://app:secret@10.0.0.5:5432/koda?sslmode=disable",
			localAddr: "127.0.0.1:41235",
			want:      "postgres://app:secret@127.0.0.1:41235/koda?sslmode=disable",
		},
		{
			name:      "postgres kv replace host and port",
			driver:    "postgres",
			dsn:       "host=10.0.0.5 port=5432 user=app password=secret dbname=koda sslmode=disable",
			localAddr: "127.0.0.1:41236",
			want:      "host=127.0.0.1 port=41236 user=app password=secret dbname=koda sslmode=disable",
		},
		{
			name:      "postgres kv add missing port",
			driver:    "postgres",
			dsn:       "host=10.0.0.5 user=app password=secret dbname=koda",
			localAddr: "127.0.0.1:41237",
			want:      "host=127.0.0.1 user=app password=secret dbname=koda port=41237",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rewriteDBDSN(tc.driver, tc.dsn, tc.localAddr)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildSSHAuthMethod(t *testing.T) {
	t.Run("password auth", func(t *testing.T) {
		_, authType, err := buildSSHAuthMethod(SSHConfig{Password: "secret"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if authType != "password" {
			t.Fatalf("got authType=%q, want password", authType)
		}
	})

	t.Run("private key takes precedence over password", func(t *testing.T) {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("generate key: %v", err)
		}
		block, err := ssh.MarshalPrivateKey(priv, "")
		if err != nil {
			t.Fatalf("marshal private key: %v", err)
		}
		keyPath := filepath.Join(t.TempDir(), "id_ed25519")
		if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatalf("write key: %v", err)
		}

		_, authType, err := buildSSHAuthMethod(SSHConfig{
			PrivateKeyPath: keyPath,
			Password:       "ignored-password",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if authType != "private_key" {
			t.Fatalf("got authType=%q, want private_key", authType)
		}
	})

	t.Run("missing auth fails", func(t *testing.T) {
		if _, _, err := buildSSHAuthMethod(SSHConfig{}); err == nil {
			t.Fatal("expected error when neither private key nor password is provided")
		}
	})

	t.Run("missing key file fails", func(t *testing.T) {
		if _, _, err := buildSSHAuthMethod(SSHConfig{PrivateKeyPath: "/nonexistent/id_ed25519"}); err == nil {
			t.Fatal("expected error for missing private key file")
		}
	})
}
