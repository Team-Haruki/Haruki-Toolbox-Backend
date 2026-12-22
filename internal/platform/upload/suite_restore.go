package upload

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/gamemerge"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/nuverserestore"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

type SuiteRestorePurpose string

const (
	SuiteRestorePurposeDatabase SuiteRestorePurpose = "database"
	SuiteRestorePurposeSync     SuiteRestorePurpose = "sync"
)

type SuiteRestoreOptions struct {
	Purpose SuiteRestorePurpose
}

type SuiteRestoreReport struct {
	Region         string              `json:"region"`
	Source         string              `json:"source,omitempty"`
	Purpose        SuiteRestorePurpose `json:"purpose"`
	Enabled        bool                `json:"enabled"`
	RestorerLoaded bool                `json:"restorerLoaded"`
	RestoredFields int                 `json:"restoredFields"`
	FailedFields   []string            `json:"failedFields,omitempty"`

	Mismatches []nuverserestore.SuiteFieldMismatch `json:"mismatches,omitempty"`
}

// maxLoggedMismatches bounds the warning about one upload, because the uploader
// decides what does not match.
const maxLoggedMismatches = 20

// warnAboutMismatches logs what the schema of the region does not cover, in one
// line without any content. A line for every upload means that the game changed
// and the schema file is due for an update. That is urgent if the line names a
// history: its positional rows are not stored, and the game may stop sending
// them.
func (r SuiteRestoreReport) warnAboutMismatches(logger *harukiLogger.Logger) {
	if len(r.Mismatches) == 0 {
		return
	}
	listed := make([]string, 0, maxLoggedMismatches+1)
	for _, mismatch := range r.Mismatches[:min(len(r.Mismatches), maxLoggedMismatches)] {
		listed = append(listed, mismatch.String())
	}
	if more := len(r.Mismatches) - len(listed); more > 0 {
		listed = append(listed, fmt.Sprintf("%d more", more))
	}
	consequence := "lists with rows that do not fit are stored as sent"
	if histories := r.histories(); len(histories) > 0 {
		consequence += fmt.Sprintf(", except that the positional rows of %s are not added to the saved history", strings.Join(histories, ", "))
	}
	cmp.Or(logger, harukiLogger.DefaultLogger).Warnf(
		"Suite upload does not match the schema: server=%s fields=%d [%s]; %s; values after the last known column are dropped",
		r.Region, len(r.Mismatches), strings.Join(listed, ", "), consequence)
}

// histories names the lists left as arrays that the database accumulates. The
// merge takes records only, so it ignores their positional rows.
func (r SuiteRestoreReport) histories() []string {
	var names []string
	for _, field := range r.FailedFields {
		if gamemerge.IsMergedKey(field) {
			names = append(names, field)
		}
	}
	return names
}

// SuiteRestoreServiceOptions contains the immutable startup configuration for
// suite restoration. NewSuiteRestoreService defensively copies every
// collection, so later mutation of the source Config cannot affect a running
// application instance.
type SuiteRestoreServiceOptions struct {
	MysekaiRestorer *nuverserestore.MysekaiRestorer
	StructuresFile  map[string]string
	// MaxRows bounds the positional rows restored from one document; a value
	// that is not positive means nuverserestore.DefaultMaxRows.
	MaxRows int
}

// SuiteRestoreService owns the schema-derived restorers and their degraded
// load status for one application instance. All fields are populated during
// construction and remain read-only afterwards, making Restore safe for
// concurrent upload and data-sync requests.
type SuiteRestoreService struct {
	mysekaiRestorer *nuverserestore.MysekaiRestorer
	initialized     bool
	structuresFile  map[string]string
	maxRows         int

	restorers    map[string]*nuverserestore.SuiteRestorer
	sources      map[string]string
	loadFailures map[string]string
}

func NewSuiteRestoreService(options SuiteRestoreServiceOptions) *SuiteRestoreService {
	service := &SuiteRestoreService{
		initialized:     true,
		mysekaiRestorer: options.MysekaiRestorer,
		structuresFile:  copyStringMap(options.StructuresFile),
		maxRows:         options.MaxRows,
		restorers:       make(map[string]*nuverserestore.SuiteRestorer),
		sources:         make(map[string]string),
		loadFailures:    make(map[string]string),
	}

	for region, path := range service.structuresFile {
		if path == "" {
			continue
		}
		restorer, err := loadSuiteRestorer(path)
		if err != nil {
			harukiLogger.Errorf("failed to load suite structure file for region %s (%s): %v", region, path, err)
			service.loadFailures[region] = err.Error()
			continue
		}
		if broken := restorer.BrokenRecords(); len(broken) > 0 {
			harukiLogger.Errorf("suite structure file for region %s (%s) is incomplete: rows of %s are not restored, because the integer keys of their columns are not 0, 1, 2 and so on", region, path, strings.Join(broken, ", "))
		}
		service.restorers[region] = restorer
		service.sources[region] = path
	}

	return service
}

func copyStringMap(source map[string]string) map[string]string {
	copy := make(map[string]string, len(source))
	for key, value := range source {
		copy[key] = value
	}
	return copy
}

func loadSuiteRestorer(path string) (*nuverserestore.SuiteRestorer, error) {
	return nuverserestore.NewSuiteFromFile(path)
}

func (s *SuiteRestoreService) Restore(
	server utils.SupportedDataUploadServer,
	data map[string]any,
	options SuiteRestoreOptions,
) (map[string]any, SuiteRestoreReport, error) {
	purpose := normalizeSuiteRestorePurpose(options.Purpose)
	report := SuiteRestoreReport{
		Region:  string(server),
		Purpose: purpose,
		Enabled: true,
	}
	if s == nil || !s.initialized {
		report.Enabled = false
		return data, report, fmt.Errorf("suite restore service is not initialized")
	}

	restorer := s.restorers[string(server)]
	report.Source = s.sources[string(server)]
	report.RestorerLoaded = restorer != nil
	if restorer == nil {
		return data, report, nil
	}

	restored, restoreReport, err := restorer.RestoreFieldsWithLimit(data, s.maxRows)
	if err != nil {
		return data, report, err
	}
	report.RestoredFields = restoreReport.RestoredFields
	report.FailedFields = restoreReport.FailedFields
	report.Mismatches = restoreReport.Mismatches
	return restored, report, nil
}

// restoresRows reports whether anything turns the positional rows of server
// into maps.
func (s *SuiteRestoreService) restoresRows(server utils.SupportedDataUploadServer) bool {
	return s != nil && (s.restorers[string(server)] != nil || s.mysekaiRestorer.Fingerprint(string(server)) != "")
}

func normalizeSuiteRestorePurpose(purpose SuiteRestorePurpose) SuiteRestorePurpose {
	switch purpose {
	case SuiteRestorePurposeDatabase, SuiteRestorePurposeSync:
		return purpose
	default:
		return SuiteRestorePurposeDatabase
	}
}

// LoadStatus reports the immutable constructor result. The returned failure
// map is always a copy so health/status consumers cannot mutate service state.
func (s *SuiteRestoreService) LoadStatus() (int, map[string]string) {
	if s == nil || !s.initialized {
		return 0, map[string]string{"service": "suite restore service is not initialized"}
	}
	return len(s.restorers), copyStringMap(s.loadFailures)
}

func (s *SuiteRestoreService) MysekaiRestorer() *nuverserestore.MysekaiRestorer {
	if s == nil {
		return nil
	}
	return s.mysekaiRestorer
}
