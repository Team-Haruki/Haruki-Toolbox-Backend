package bootstrap

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	_ "github.com/mattn/go-sqlite3"
)

func TestInheritVaultStaysOffWithAnotherMasterKeyFile(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	db.User.Create().SetID("u1").SetName("u1").SetEmail("u1@example.com").ExecX(t.Context())
	var log bytes.Buffer
	open := func(fill byte) *inheritvault.Store {
		path := filepath.Join(t.TempDir(), "key")
		if err := os.WriteFile(path, bytes.Repeat([]byte{fill}, 32), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := harukiConfig.Config{InheritVault: harukiConfig.InheritVaultConfig{MasterKeyFile: path, MasterKeyVersion: 1}}
		return newInheritVaultStore(cfg, &applicationResources{toolboxClient: db, redisClient: &harukiRedis.HarukiRedisManager{}},
			harukiLogger.NewLogger("test", "INFO", &log))
	}
	u, err := open(1).CreateKey(t.Context(), "u1", inheritvault.SecretKindPassword, []byte("pw-123456"))
	if err != nil {
		t.Fatal(err)
	}
	u.Close()
	if !open(1).Available() {
		t.Fatal("the vault is off with its own key")
	}
	if open(2).Available() {
		t.Fatal("the vault runs with a key that opens nothing")
	}
	if !bytes.Contains(log.Bytes(), []byte("opens none of the stored keys")) {
		t.Fatalf("log = %s", log.String())
	}
}
