package bootstrap

import (
	"bytes"
	"net"
	"strings"
	"testing"
	"time"

	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/jackc/pgx/v5/pgproto3"
)

func TestDatabaseURLErrorsDoNotShowThePassword(t *testing.T) {
	for _, dsn := range []string{"postgres://app:s3cr%zzet@db.example.test/toolbox", "postgres://app:s3cr/et@db.example.test/toolbox"} {
		if _, err := openTunedSQLDB("postgres", dsn, 1, 1); err == nil || strings.Contains(err.Error(), "s3cr") {
			t.Errorf("open: %v", err)
		}
	}
	db, err := openTunedSQLDB("postgres", "postgres://app:s3cret@db.example.test/toolbox", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
}

// slowPostgres speaks just enough of the protocol for the simple queries of one
// connection. The second row of an answer comes after delay.
func slowPostgres(t *testing.T, delay time.Duration) (address string) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		server := pgproto3.NewBackend(conn, conn)
		if _, err := server.ReceiveStartupMessage(); err != nil {
			return
		}
		server.Send(&pgproto3.AuthenticationOk{})
		for {
			server.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if server.Flush() != nil {
				return
			}
			if message, err := server.Receive(); err != nil {
				return
			} else if _, query := message.(*pgproto3.Query); !query {
				return
			}
			server.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{{Name: []byte("id"), DataTypeOID: 20}}})
			server.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("1")}})
			_ = server.Flush()
			time.Sleep(delay)
			server.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("2")}})
			server.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 2")})
		}
	}()
	return listener.Addr().String()
}

func TestDatabaseLogsSlowStatements(t *testing.T) {
	var out bytes.Buffer
	harukiLogger.SetGlobalFileWriter(&out)
	t.Cleanup(func() { harukiLogger.SetGlobalFileWriter(nil) })
	db, err := openTunedSQLDB("postgres", "postgres://app:s3cret@"+slowPostgres(t, 600*time.Millisecond)+"/toolbox?sslmode=disable", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT id FROM "users" WHERE name = 'FAKEsecret'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	read := 0
	for rows.Next() {
		read++
	}
	if read != 2 || rows.Err() != nil {
		t.Fatalf("read %d rows: %v", read, rows.Err())
	}
	if got := out.String(); !strings.Contains(got, `slow statement database=toolbox statement="SELECT users" duration=`) || strings.Contains(got, "FAKEsecret") {
		t.Errorf("log: %q", got)
	}
}
