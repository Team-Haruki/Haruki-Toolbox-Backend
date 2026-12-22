package story

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/storytranslation"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// TranslationLang is the only machine-translation target for now.
const TranslationLang = "zh-Hans"

// failedRetryAfter keeps a failed episode out of the queue for a while.
const failedRetryAfter = 6 * time.Hour

// maxFailedAttempts is how often an episode may fail before it is tried only
// every exhaustedRetryAfter and the public API reports it as failed.
const maxFailedAttempts = 5

// exhaustedRetryAfter is long, so an episode that always fails costs little,
// but it is not forever: a new model or prompt may manage the text.
const exhaustedRetryAfter = 7 * 24 * time.Hour

// maxStoredError is in bytes and stays below the limit of the error column.
const maxStoredError = 1900

const maxPendingRetranslations = 32

// Service owns the translation worker.
type Service struct {
	cfg    config.StoryConfig
	db     *postgresql.Client
	logger *harukiLogger.Logger
	fetch  *fetcher
	tr     *translator // nil when translation is disabled
	gloss  glossaryCache
	stops  runStops // only translateRun uses it

	retranslate   chan string
	retranslateMu sync.Mutex
	queued        map[string]bool // what retranslate holds, under retranslateMu

	mu      sync.RWMutex
	catalog *Catalog
}

// New validates the configuration; nil means the feature is off.
func New(cfg config.StoryConfig, db *postgresql.Client, logger *harukiLogger.Logger) (*Service, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if cfg.RegistryBaseURL == "" || cfg.AssetBaseURL == "" {
		return nil, fmt.Errorf("story: registry_base_url and asset_base_url are required")
	}
	ua := cfg.UserAgent
	if ua == "" {
		ua = "Haruki-Toolbox-Backend"
	}
	httpClient := &http.Client{Timeout: 2 * time.Minute}
	s := &Service{
		cfg:         cfg,
		db:          db,
		logger:      logger,
		fetch:       newFetcher(cfg.RegistryBaseURL, cfg.AssetBaseURL, ua, httpClient),
		retranslate: make(chan string, maxPendingRetranslations),
		queued:      map[string]bool{},
		stops:       runStops{},
	}
	if tc := cfg.Translation; tc.Enabled {
		if tc.LLMBaseURL == "" || tc.LLMAPIKey == "" || tc.LLMModel == "" {
			return nil, fmt.Errorf("story: translation needs llm_base_url, llm_api_key and llm_model")
		}
		timeout := time.Duration(tc.LLMTimeoutSeconds) * time.Second
		if timeout <= 0 {
			timeout = 15 * time.Minute
		}
		s.tr = &translator{
			llm: &llmClient{
				baseURL: tc.LLMBaseURL, apiKey: tc.LLMAPIKey, model: tc.LLMModel, timeout: timeout,
				client: &http.Client{}, retries: 3, backoff: 30 * time.Second,
			},
			chunkLines: tc.ChunkLines,
		}
	}
	return s, nil
}

// Start launches the background loops and returns a wait function to call
// after ctx is cancelled.
func (s *Service) Start(ctx context.Context) func() {
	var wg sync.WaitGroup
	every := time.Duration(s.cfg.Translation.IntervalMinutes) * time.Minute
	if every <= 0 {
		every = 30 * time.Minute
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		translate := func() { harukiBackground.Guard("story translation run", func() { s.translateRun(ctx) }) }
		translate()
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				translate()
			case id := <-s.retranslate:
				harukiBackground.Guard("story retranslation", func() { s.translateQueuedEpisode(ctx, id) })
			}
		}
	}()
	return wg.Wait
}

func (s *Service) translateQueuedEpisode(ctx context.Context, id string) {
	s.retranslateMu.Lock()
	delete(s.queued, id)
	s.retranslateMu.Unlock()
	if err := s.retranslateEpisode(ctx, id); err != nil {
		s.logger.Warnf("story retranslation %s failed: %v", id, err)
	}
}

func (s *Service) retranslateEpisode(ctx context.Context, id string) error {
	catalog := s.currentCatalog()
	if catalog == nil || !catalog.JPOnly(id) {
		return nil
	}
	// Startup or a scheduled pass may have already rebuilt the deleted row.
	exists, err := s.db.StoryTranslation.Query().
		Where(storytranslation.ScenarioID(id), storytranslation.Lang(TranslationLang)).
		Exist(ctx)
	if err != nil || exists {
		return err
	}
	ep := catalog.ByID[id]
	scn, err := s.scenario(ctx, ep)
	if err != nil {
		return err
	}
	if scn == nil {
		return errors.New("the scenario is not exported yet")
	}
	return s.translateEpisode(ctx, catalog, ep, scn)
}

func (s *Service) refreshCatalog(ctx context.Context) (*Catalog, error) {
	c, err := buildCatalog(ctx, s.fetch)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.catalog = c
	s.mu.Unlock()
	return c, nil
}

func (s *Service) currentCatalog() *Catalog {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.catalog
}

// translateRun refreshes the catalog and translates pending JP-only episodes.
func (s *Service) translateRun(ctx context.Context) {
	c, err := s.refreshCatalog(ctx)
	if err != nil {
		s.logger.Warnf("story catalog refresh failed: %v", err)
		return
	}
	if s.tr == nil {
		return
	}
	rows, err := s.db.StoryTranslation.Query().
		Where(storytranslation.Lang(TranslationLang)).
		Select(storytranslation.FieldScenarioID, storytranslation.FieldStatus, storytranslation.FieldAttempts, storytranslation.FieldUpdatedAt).
		All(ctx)
	if err != nil {
		s.logger.Warnf("story translation query failed: %v", err)
		return
	}
	skip := map[string]bool{}
	for _, r := range rows {
		switch {
		case r.Status == storytranslation.StatusDone:
			skip[r.ScenarioID] = true
			delete(s.stops, r.ScenarioID)
		case time.Since(r.UpdatedAt) < retryAfter(r.Attempts):
			skip[r.ScenarioID] = true
		}
	}
	s.stops.serviceWorked(s.tr.llm.workedAt())
	left := func() []*Episode {
		return c.pendingOrder(func(id string) bool { return skip[id] || s.stops.waiting(id) })
	}
	pending := left()
	if len(pending) == 0 {
		return
	}
	limit := s.cfg.Translation.MaxEpisodesPerRun
	thisRun := len(pending)
	if limit > 0 && limit < thisRun {
		thisRun = limit
	}
	workers := max(1, s.cfg.Translation.Concurrency)
	s.logger.Infof("story translation: %d JP-only episodes pending (this run: %d, %d at a time)", len(pending), thisRun, workers)

	run := &runState{limit: int64(limit)}
	others, suspects := s.stops.split(pending)
	// After an outage the others go one by one until the service answers. Then
	// the episodes that met the outage have their place back, in this run: it
	// may take the whole backlog, or all that a quota allows.
	for s.stops.unproven() && len(others) > 0 && ctx.Err() == nil && !run.over() {
		skip[others[0].ScenarioID] = true
		s.translateSeries(ctx, c, others[:1], 1, run)
		s.stops.serviceWorked(s.tr.llm.workedAt())
		others, suspects = s.stops.split(left())
	}
	// Suspects start when the others are done, so they cannot cut them short.
	s.translateSeries(ctx, c, others, workers, run)
	s.translateSeries(ctx, c, suspects, workers, run)
	s.stops.serviceWorked(s.tr.llm.workedAt())
	if end := run.end.Load(); end != nil {
		s.stops.add(end.ep.ScenarioID, end.at)
	}
}

// runState is what the workers of one run share.
type runState struct {
	limit   int64                  // episodes the run may start; 0 = no limit
	started atomic.Int64           // episodes that took one of these places
	end     atomic.Pointer[runEnd] // set once the service failed
}

// runEnd is the episode that met a failure of the service, and when.
type runEnd struct {
	ep *Episode
	at time.Time
}

func (r *runState) full(started int64) bool { return r.limit > 0 && started > r.limit }

func (r *runState) over() bool { return r.end.Load() != nil || r.full(r.started.Load()+1) }

// translateSeries runs series in parallel; a series stays on one worker, in
// the given order, so each episode sees the summaries of the ones before it.
func (s *Service) translateSeries(ctx context.Context, c *Catalog, episodes []*Episode, workers int, run *runState) {
	var series [][]*Episode
	at := map[string]int{}
	for _, ep := range episodes {
		i, ok := at[ep.SeriesKey]
		if !ok {
			i = len(series)
			at[ep.SeriesKey] = i
			series = append(series, nil)
		}
		series[i] = append(series[i], ep)
	}
	queue := make(chan []*Episode)
	var wg sync.WaitGroup
	for range min(workers, len(series)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for eps := range queue {
				for _, ep := range eps {
					if ctx.Err() != nil || run.over() {
						break
					}
					err := harukiBackground.GuardErr("story translation", func() error { return s.runEpisode(ctx, c, ep, run) })
					var down errServiceDown
					switch {
					case errors.As(err, &down):
						if run.end.CompareAndSwap(nil, &runEnd{ep: ep, at: time.Now()}) {
							s.logger.Errorf("story translation run stopped at %s, the translation service failed: %v", ep.ScenarioID, err)
						}
					case err != nil:
						s.logger.Warnf("story translation %s failed: %v", ep.ScenarioID, err)
					}
				}
			}
		}()
	}
	for _, eps := range series {
		if ctx.Err() != nil || run.over() {
			break
		}
		queue <- eps
	}
	close(queue)
	wg.Wait()
}

// runEpisode translates one episode of a run if a place is left.
func (s *Service) runEpisode(ctx context.Context, c *Catalog, ep *Episode, run *runState) error {
	scn, err := s.scenario(ctx, ep)
	if err == nil && scn == nil {
		return nil // not exported yet: it takes no place, a later run looks again
	}
	if run.end.Load() != nil || run.full(run.started.Add(1)) {
		return nil // another worker was faster
	}
	if err != nil {
		return err
	}
	return s.translateEpisode(ctx, c, ep, scn)
}

// retryAfter is how long an episode waits after its latest failure.
func retryAfter(attempts int) time.Duration {
	if attempts >= maxFailedAttempts {
		return exhaustedRetryAfter
	}
	return failedRetryAfter
}

// scenario returns the episode's JP file; nil means it is not exported yet.
func (s *Service) scenario(ctx context.Context, ep *Episode) (*Scenario, error) {
	for _, p := range ep.Paths {
		if scn, err := s.fetch.scenario(ctx, "jp", p); err != nil || scn != nil {
			return scn, err
		}
	}
	return nil, nil
}

func (s *Service) translateEpisode(ctx context.Context, c *Catalog, ep *Episode, scn *Scenario) error {
	gloss, err := s.gloss.get(ctx, s.fetch)
	if err != nil {
		return err
	}
	siblings := c.Series[ep.SeriesKey]
	var summaries []string
	for _, sib := range siblings {
		if sib.No >= ep.No {
			break
		}
		row, err := s.db.StoryTranslation.Query().
			Where(storytranslation.ScenarioID(sib.ScenarioID), storytranslation.Lang(TranslationLang), storytranslation.StatusEQ(storytranslation.StatusDone)).
			Only(ctx)
		if err == nil && row.Summary != "" {
			summaries = append(summaries, fmt.Sprintf("%s「%s」：%s", sib.Label, sib.Title, row.Summary))
		}
	}
	started := time.Now()
	res, terr := s.tr.translate(ctx, scn, promptContext{Episode: ep, Siblings: siblings, Summaries: summaries, Glossary: gloss})
	if down := (errServiceDown{}); errors.As(terr, &down) {
		return terr // not the episode's fault, so nothing is counted against it
	}
	if terr != nil {
		return s.saveFailure(ctx, ep.ScenarioID, terr)
	}
	if err := s.save(ctx, ep.ScenarioID, sourceHash(scn), res); err != nil {
		return err
	}
	s.logger.Infof("story translation %s done: %d lines in %s (%d+%d tokens)", ep.ScenarioID, len(res.Lines), time.Since(started).Round(time.Second), res.Usage.PromptTokens, res.Usage.CompletionTokens)
	return nil
}

func (s *Service) save(ctx context.Context, id, hash string, res *translation) error {
	existing, err := s.db.StoryTranslation.Query().
		Where(storytranslation.ScenarioID(id), storytranslation.Lang(TranslationLang)).Only(ctx)
	if err != nil && !postgresql.IsNotFound(err) {
		return err
	}
	if existing != nil {
		return existing.Update().
			SetStatus(storytranslation.StatusDone).SetSourceHash(hash).SetModel(s.cfg.Translation.LLMModel).
			SetNames(res.Names).SetLines(res.Lines).SetEffects(res.Effects).SetSummary(res.Summary).SetError("").
			AddAttempts(1).SetPromptTokens(res.Usage.PromptTokens).SetCompletionTokens(res.Usage.CompletionTokens).
			Exec(ctx)
	}
	return s.db.StoryTranslation.Create().
		SetScenarioID(id).SetLang(TranslationLang).SetSourceRegion("jp").SetSourceHash(hash).
		SetStatus(storytranslation.StatusDone).SetModel(s.cfg.Translation.LLMModel).
		SetNames(res.Names).SetLines(res.Lines).SetEffects(res.Effects).SetSummary(res.Summary).SetAttempts(1).
		SetPromptTokens(res.Usage.PromptTokens).SetCompletionTokens(res.Usage.CompletionTokens).
		Exec(ctx)
}

func (s *Service) saveFailure(ctx context.Context, id string, cause error) error {
	msg := storedError(cause)
	existing, err := s.db.StoryTranslation.Query().
		Where(storytranslation.ScenarioID(id), storytranslation.Lang(TranslationLang)).Only(ctx)
	switch {
	case err == nil && existing.Status == storytranslation.StatusDone:
		// keep the old good translation; only note the error
		_ = existing.Update().SetError(msg).Exec(ctx)
	case err == nil:
		_ = existing.Update().SetError(msg).AddAttempts(1).Exec(ctx)
	case postgresql.IsNotFound(err):
		_ = s.db.StoryTranslation.Create().SetScenarioID(id).SetLang(TranslationLang).
			SetStatus(storytranslation.StatusFailed).SetError(msg).SetAttempts(1).Exec(ctx)
	}
	return cause
}

// storedError is the error text for the database: cut between characters and
// without the bytes PostgreSQL refuses in text, which would lose the failure.
func storedError(err error) string {
	msg := err.Error()
	msg = strings.ToValidUTF8(msg[:min(len(msg), maxStoredError)], "")
	return strings.ReplaceAll(msg, "\x00", "")
}
