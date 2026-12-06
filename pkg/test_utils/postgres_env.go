package test_utils

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/jsonc"
)

// PostgresUrlEnv names the environment variable that switches the api tests from SQLite to PostgreSQL. Its value is
// a URL of the form postgres://user:password@host:port/logindb: the user must be allowed to create databases, and
// logindb is an existing database the helper connects to for CREATE DATABASE / DROP DATABASE (the tests themselves
// run in databases of their own). Unset, nothing changes: the tests use SQLite as before.
//
// The URL is never logged: it carries the password.
const PostgresUrlEnv = "EVGO_TEST_POSTGRES_URL"

// PostgresTestServer is the PostgreSQL server the tests were pointed at.
type PostgresTestServer struct {
	Host     string
	Port     uint16
	User     string
	Password string
	// LoginDb is the existing database used for CREATE DATABASE / DROP DATABASE.
	LoginDb string
}

// PostgresFromEnv reads PostgresUrlEnv. The second result is false when the variable is unset; a malformed value fails
// the test, so a typo cannot silently run everything on SQLite.
func PostgresFromEnv(t *testing.T) (*PostgresTestServer, bool) {

	value := os.Getenv(PostgresUrlEnv)
	if value == "" {
		return nil, false
	}

	u, err := url.Parse(value)
	// the error of url.Parse can quote the input: do not print it
	require.NoErrorf(t, err, "%s is not a valid URL", PostgresUrlEnv)
	require.Containsf(t, []string{"postgres", "postgresql"}, u.Scheme, "%s must start with postgres://", PostgresUrlEnv)
	require.NotEmptyf(t, u.Hostname(), "%s has no host", PostgresUrlEnv)
	require.NotNilf(t, u.User, "%s has no user", PostgresUrlEnv)

	s := &PostgresTestServer{}
	s.Host = u.Hostname()
	s.User = u.User.Username()
	s.Password, _ = u.User.Password()
	s.LoginDb = u.Path
	if len(s.LoginDb) > 0 && s.LoginDb[0] == '/' {
		s.LoginDb = s.LoginDb[1:]
	}
	if s.LoginDb == "" {
		s.LoginDb = "postgres"
	}
	s.Port = 5432
	if u.Port() != "" {
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		require.NoErrorf(t, err, "%s has a bad port", PostgresUrlEnv)
		s.Port = uint16(port)
	}
	return s, true
}

func (s *PostgresTestServer) connect(t *testing.T) *pgx.Conn {
	cfg, err := pgx.ParseConfig(fmt.Sprintf("host=%s port=%d user=%s dbname=%s sslmode=disable", s.Host, s.Port, s.User, s.LoginDb))
	require.NoError(t, err)
	cfg.Password = s.Password
	conn, err := pgx.ConnectConfig(context.Background(), cfg)
	// a failed connect can name the host: fine, but never the password
	require.NoErrorf(t, err, "cannot connect to the PostgreSQL server named by %s (host %s, port %d, user %s)", PostgresUrlEnv, s.Host, s.Port, s.User)
	return conn
}

// CreateDatabase creates a database with a unique name and drops it (forcing off any connection left) when the test
// ends. t.Cleanup runs last-in first-out: register the cleanup that closes the app after calling this, so the app
// closes before the database goes away.
func (s *PostgresTestServer) CreateDatabase(t *testing.T) string {

	suffix := make([]byte, 6)
	_, err := rand.Read(suffix)
	require.NoError(t, err)
	name := "evgo_t_" + hex.EncodeToString(suffix)

	conn := s.connect(t)
	defer conn.Close(context.Background())
	_, err = conn.Exec(context.Background(), fmt.Sprintf("CREATE DATABASE %s", name))
	require.NoErrorf(t, err, "cannot create database %s", name)

	t.Cleanup(func() {
		conn := s.connect(t)
		defer conn.Close(context.Background())
		// FORCE terminates the sessions still open on the database, and a role that is not a superuser may not
		// terminate an autovacuum worker that happens to be there ("permission denied to terminate process"): it is
		// gone a moment later, so try again.
		var err error
		for attempt := 0; attempt < 20; attempt++ {
			_, err = conn.Exec(context.Background(), fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name))
			if err == nil {
				return
			}
			time.Sleep(250 * time.Millisecond)
		}
		require.NoErrorf(t, err, "cannot drop database %s", name)
	})
	return name
}

// DbConfig is the "db" section of a test config for a database of this server.
func (s *PostgresTestServer) DbConfig(dbName string) map[string]interface{} {
	return map[string]interface{}{
		"db_provider": "postgres",
		"db_host":     s.Host,
		"db_port":     s.Port,
		"db_user":     s.User,
		"db_password": s.Password,
		"db_name":     dbName,
	}
}

// DeriveConfigFile writes a copy of the (JSON or JSONC) test config file srcPath into the test's temp folder with its
// top-level "db" section replaced by the config of dbName on this server, and returns the path of the copy (mode
// 0600: it holds the password). The config is read twice by the test harness (once to migrate the models, once for the
// app), so the database has to be named in the file, not set on the loaded config.
func (s *PostgresTestServer) DeriveConfigFile(t *testing.T, srcPath string, dbName string) string {

	data, err := os.ReadFile(srcPath)
	require.NoError(t, err)
	cfg := map[string]interface{}{}
	require.NoErrorf(t, json.Unmarshal(jsonc.ToJSON(data), &cfg), "cannot parse %s", srcPath)
	cfg["db"] = s.DbConfig(dbName)

	out, err := json.MarshalIndent(cfg, "", "  ")
	require.NoError(t, err)
	dst := filepath.Join(t.TempDir(), "postgres_"+filepath.Base(srcPath))
	if filepath.Ext(dst) != ".json" {
		dst += ".json"
	}
	require.NoError(t, os.WriteFile(dst, out, 0600))
	return dst
}
