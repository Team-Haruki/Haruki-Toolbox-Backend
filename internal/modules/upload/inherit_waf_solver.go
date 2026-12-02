package upload

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	json "encoding/json/v2"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"

	"github.com/google/uuid"
)

const (
	inheritWAFSolveAttempts = 3
	inheritWAFSolveTimeout  = 60 * time.Second
	inheritWAFSolveLockTTL  = 70 * time.Second
	inheritWAFSolveWait     = time.Second
	inheritWAFSolveMaxWait  = 4 * time.Minute
	inheritWAFSolveMaxBody  = 16 << 10
	inheritWAFSolveLockKey  = "inherit:waf-solve:jp"
)

var errWAFSolveFailed = errors.New("WAF solve failed")

var wafSolverHTTPClient = &http.Client{
	Transport:     &http.Transport{Proxy: nil, ResponseHeaderTimeout: inheritWAFSolveTimeout},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type wafSolverResponse struct {
	ErrorID  int    `json:"errorId"`
	Status   string `json:"status"`
	Solution struct {
		Token string `json:"token"`
	} `json:"solution"`
}

func (s *inheritService) wafSolverConfigured(server harukiUtils.SupportedInheritUploadServer) bool {
	return server == harukiUtils.SupportedInheritUploadServerJP && strings.TrimSpace(s.deps.InheritWAFSolverURL) != ""
}

// solveWAF asks the private solver to solve one challenge. The key and token
// are never included in errors or logs. It bypasses the game's outbound proxy:
// the solver itself must run on the same game egress.
func (s *inheritService) solveWAF(ctx context.Context) (string, error) {
	host := strings.TrimSpace(s.deps.SekaiClient.JPServerAPIHost)
	if host == "" {
		return "", errWAFSolveFailed
	}
	input := struct {
		ClientKey string `json:"clientKey"`
		Task      struct {
			Type       string `json:"type"`
			WebsiteURL string `json:"websiteURL"`
		} `json:"task"`
	}{ClientKey: s.deps.InheritWAFSolverKey}
	input.Task.Type = "AntiAwsWafTaskProxyLess"
	input.Task.WebsiteURL = "https://" + host + "/"
	body, err := json.Marshal(input)
	if err != nil {
		return "", errWAFSolveFailed
	}
	endpoint := strings.TrimRight(strings.TrimSpace(s.deps.InheritWAFSolverURL), "/") + "/solve"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", errWAFSolveFailed
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := wafSolverHTTPClient.Do(req)
	if err != nil {
		return "", errWAFSolveFailed
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errWAFSolveFailed
	}
	limited, err := io.ReadAll(io.LimitReader(resp.Body, inheritWAFSolveMaxBody+1))
	if err != nil || len(limited) > inheritWAFSolveMaxBody {
		return "", errWAFSolveFailed
	}
	var out wafSolverResponse
	if json.Unmarshal(limited, &out) != nil || out.ErrorID != 0 || out.Status != "ready" ||
		out.Solution.Token == "" || len(out.Solution.Token) > inheritWAFTokenMaxLen ||
		strings.ContainsAny(out.Solution.Token, "\r\n\x00") {
		return "", errWAFSolveFailed
	}
	return out.Solution.Token, nil
}

const releaseWAFSolveLockScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
    return redis.call('DEL', KEYS[1])
end
return 0
`

func (s *inheritService) releaseWAFSolveLock(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.redis.Eval(ctx, releaseWAFSolveLockScript, []string{inheritWAFSolveLockKey}, id).Err()
}

// autoSolveWAF makes at most three failed solve attempts before the caller
// switches to the human socket. A Redis lock keeps replicas from solving the
// same shared token concurrently. A waiting job can use another job's solve.
func (s *inheritService) reportWAFSolveAttempt(rt *jobRuntime, step string, attempt int, status string) {
	now := s.now()
	name := "auto_" + strconv.Itoa(attempt)
	s.update(rt, &jobEvent{Step: step, Substep: name, Status: status, At: &now}, func(j *inheritJob) {
		st := j.step(step)
		if st == nil {
			return
		}
		for i := range st.Substeps {
			if st.Substeps[i].Name == name {
				st.Substeps[i].Status, st.Substeps[i].At = status, &now
				return
			}
		}
		st.Substeps = append(st.Substeps, jobSubstep{Name: name, Status: status, At: &now})
	})
}

func (s *inheritService) autoSolveWAF(rt *jobRuntime, server harukiUtils.SupportedInheritUploadServer, game inheritGame, shutdown <-chan struct{}, step string) bool {
	deadline := time.Now().Add(inheritWAFSolveMaxWait)
	failed := 0
	for failed < inheritWAFSolveAttempts && time.Now().Before(deadline) {
		if s.injectFreshToken(rt, server, game) {
			return true
		}
		if s.isCancelled(rt) || shutdownRequested(shutdown) {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), inheritWAFSolveTimeout)
		go func() {
			select {
			case <-rt.cancelCh:
				cancel()
			case <-shutdown:
				cancel()
			case <-ctx.Done():
			}
		}()
		id := uuid.NewString()
		claimed, err := s.redis.SetNX(ctx, inheritWAFSolveLockKey, id, inheritWAFSolveLockTTL).Result()
		if err != nil {
			cancel()
			failed++
			s.reportWAFSolveAttempt(rt, step, failed, "failed")
			continue
		}
		if !claimed {
			cancel()
			select {
			case <-time.After(inheritWAFSolveWait):
			case <-rt.cancelCh:
			case <-shutdown:
			}
			continue
		}
		s.reportWAFSolveAttempt(rt, step, failed+1, "running")
		token, solveErr := s.solveWAF(ctx)
		if solveErr == nil && ctx.Err() == nil {
			game.SetWAFToken(token)
			accepted, probeErr := game.ProbeWAFToken(ctx)
			if probeErr != nil || !accepted {
				solveErr = errWAFSolveFailed
			} else {
				solveErr = s.storeWAFToken(ctx, server, token, inheritWAFTokenTTL)
			}
		}
		cancel()
		s.releaseWAFSolveLock(id)
		if solveErr != nil {
			failed++
			s.reportWAFSolveAttempt(rt, step, failed, "failed")
			continue
		}
		if s.injectFreshToken(rt, server, game) {
			s.reportWAFSolveAttempt(rt, step, failed+1, "done")
			return true
		}
		failed++
		s.reportWAFSolveAttempt(rt, step, failed, "failed")
	}
	return false
}
