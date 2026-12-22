package upload

import (
	"context"
	"strings"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
)

func TestAuthoritativeUploadPersistsFullDataAndReturnsWriteFailure(t *testing.T) {
	dsn := pgtest.Schema(t, "GAMEDATA_HANDLER_TEST_PG")
	ctx := context.Background()
	p, err := gamedata.NewPool(ctx, gamedata.PoolConfig{URL: dsn, MaxConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if _, err = gamedata.EnsureSchema(ctx, p, true, catalog.Suite(), catalog.Mysekai()); err != nil {
		t.Fatal(err)
	}
	service := gamedata.NewService(p)
	h := &DataHandler{DBManager: &database.HarukiToolboxDBManager{GameData: service}}
	id := int64(28808221489823746)
	payload := map[string]any{"userCostume3dShopItems": []any{map[string]any{"id": 1}}, "upload_time": int64(100)}
	if err := h.PersistUploadData(ctx, payload, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite, &id); err != nil {
		t.Fatal(err)
	}
	row, err := service.Suite().Fetch(ctx, id, "jp", []string{"userCostume3dShopItems"})
	if err != nil {
		t.Fatal(err)
	}
	raw, found, err := row.RawValue("userCostume3dShopItems")
	if err != nil || !found || !strings.Contains(string(raw), `"id":1`) {
		t.Fatalf("full upload was not preserved: %s, %v", raw, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.PersistUploadData(canceled, payload, utils.SupportedDataUploadServerJP, utils.UploadDataTypeSuite, &id); err == nil {
		t.Fatal("canceled upload reported success")
	}
	p.Close()
	for _, typ := range []utils.UploadDataType{utils.UploadDataTypeSuite, utils.UploadDataTypeMysekai, utils.UploadDataTypeMysekaiBirthdayParty} {
		if err := h.PersistUploadData(ctx, payload, utils.SupportedDataUploadServerJP, typ, &id); err == nil {
			t.Fatalf("%s reported success with closed PostgreSQL pool", typ)
		}
	}
}
