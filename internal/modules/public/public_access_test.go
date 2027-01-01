package public

import (
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
)

// Each kind of data has a switch of its own, and only that one opens it.
func TestValidatePublicAPIAccessFollowsTheSwitchOfTheData(t *testing.T) {
	t.Parallel()
	for _, suite := range []*schema.SuiteDataPrivacySettings{nil, {}, {AllowPublicApi: true}} {
		for _, mysekai := range []*schema.MysekaiDataPrivacySettings{nil, {}, {AllowPublicApi: true}} {
			binding := &postgresql.GameAccountBinding{
				Verified: true, Suite: suite, Mysekai: mysekai,
				Edges: postgresql.GameAccountBindingEdges{User: &postgresql.User{}},
			}
			for dataType, want := range map[harukiUtils.UploadDataType]bool{
				harukiUtils.UploadDataTypeSuite:   suite != nil && suite.AllowPublicApi,
				harukiUtils.UploadDataTypeMysekai: mysekai != nil && mysekai.AllowPublicApi,
				"profile":                         false,
			} {
				if got := validatePublicAPIAccess(binding, dataType); got != want {
					t.Errorf("%s with suite %+v and mysekai %+v: %v, want %v", dataType, suite, mysekai, got, want)
				}
			}
		}
	}
}

func TestValidatePublicAPIAccessRequiresVerifiedBinding(t *testing.T) {
	t.Parallel()

	suiteEnabled := &postgresql.GameAccountBinding{
		Verified: true,
		Edges: postgresql.GameAccountBindingEdges{
			User: &postgresql.User{Banned: false},
		},
		Suite: &schema.SuiteDataPrivacySettings{
			AllowPublicApi: true,
		},
	}
	if !validatePublicAPIAccess(suiteEnabled, harukiUtils.UploadDataTypeSuite) {
		t.Fatalf("expected verified suite binding with public api enabled to be allowed")
	}

	suiteUnverified := &postgresql.GameAccountBinding{
		Verified: false,
		Edges: postgresql.GameAccountBindingEdges{
			User: &postgresql.User{Banned: false},
		},
		Suite: &schema.SuiteDataPrivacySettings{
			AllowPublicApi: true,
		},
	}
	if validatePublicAPIAccess(suiteUnverified, harukiUtils.UploadDataTypeSuite) {
		t.Fatalf("expected unverified suite binding to be denied")
	}

	mysekaiUnverified := &postgresql.GameAccountBinding{
		Verified: false,
		Edges: postgresql.GameAccountBindingEdges{
			User: &postgresql.User{Banned: false},
		},
		Mysekai: &schema.MysekaiDataPrivacySettings{
			AllowPublicApi: true,
		},
	}
	if validatePublicAPIAccess(mysekaiUnverified, harukiUtils.UploadDataTypeMysekai) {
		t.Fatalf("expected unverified mysekai binding to be denied")
	}

	suiteOwnerBanned := &postgresql.GameAccountBinding{
		Verified: true,
		Edges: postgresql.GameAccountBindingEdges{
			User: &postgresql.User{Banned: true},
		},
		Suite: &schema.SuiteDataPrivacySettings{
			AllowPublicApi: true,
		},
	}
	if validatePublicAPIAccess(suiteOwnerBanned, harukiUtils.UploadDataTypeSuite) {
		t.Fatalf("expected banned owner to be denied")
	}

	suiteOwnerMissing := &postgresql.GameAccountBinding{
		Verified: true,
		Suite: &schema.SuiteDataPrivacySettings{
			AllowPublicApi: true,
		},
	}
	if validatePublicAPIAccess(suiteOwnerMissing, harukiUtils.UploadDataTypeSuite) {
		t.Fatalf("expected missing owner to be denied")
	}
}
