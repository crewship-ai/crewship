package api

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/runauthority"
)

type hostPipelineRunKey struct{}

// routineStarterHeader names the person who started the pipeline run a host
// call belongs to. Like the run itself, only the host may supply it.
const routineStarterHeader = "X-Crewship-Routine-Starter"

type hostRoutineStarterKey struct{}

// hostWorkOrigin is whom work a routine's own step creates is for: the person
// who started the routine, else the origin the routine carries, else nobody.
func hostWorkOrigin(ctx context.Context, tx *sql.Tx, workspace string) (string, error) {
	origin := runauthority.OriginIDFromContext(ctx)
	user, _ := ctx.Value(hostRoutineStarterKey{}).(string)
	if user == "" {
		return origin, nil
	}
	if origin != "" {
		from, err := runauthority.ValidateOriginReceipt(ctx, tx, origin, workspace)
		if err != nil {
			return "", err
		}
		if from.HumanAuthority.UserID == user {
			return origin, nil
		}
	}
	started, err := runauthority.CaptureRoutineOrigin(ctx, tx, runauthority.Starter{UserID: user, RoutineRunID: hostPipelineRunID(ctx)}, workspace)
	if err != nil {
		return "", err
	}
	return runauthority.KeepPageQuestions(ctx, tx, started.ID, workspace, origin)
}

func hostPipelineRunID(ctx context.Context) string {
	id, _ := ctx.Value(hostPipelineRunKey{}).(string)
	return id
}

// Must run inside requireInternal: only the authenticated host dispatcher may
// supply an origin for direct pipeline actions. Crew IPC cannot assert it.
func withHostChatOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pipelineRun := r.Header.Get("X-Crewship-Pipeline-Run")
		if pipelineRun != "" {
			if InternalTokenWorkspaceFromContext(r.Context()) != "" || InternalTokenCrewFromContext(r.Context()) != "" {
				replyError(w, 403, "pipeline_execution_requires_host")
				return
			}
			if len(pipelineRun) > 128 {
				replyError(w, 400, "pipeline_execution_invalid")
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), hostPipelineRunKey{}, pipelineRun))
		}
		if starter := r.Header.Get(routineStarterHeader); starter != "" {
			if pipelineRun == "" {
				replyError(w, 403, "routine_starter_requires_pipeline_run")
				return
			}
			if len(starter) > 128 {
				replyError(w, 400, "routine_starter_invalid")
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), hostRoutineStarterKey{}, starter))
		}
		id := r.Header.Get("X-Crewship-Chat-Origin")
		if id != "" {
			if InternalTokenWorkspaceFromContext(r.Context()) != "" || InternalTokenCrewFromContext(r.Context()) != "" {
				replyError(w, 403, "human_origin_requires_host")
				return
			}
			if len(id) > 128 {
				replyError(w, 400, "human_origin_invalid")
				return
			}
			if strings.HasPrefix(r.URL.Path, "/api/v1/internal/issues") && r.Method != http.MethodGet && r.Method != http.MethodHead {
				part := strings.TrimPrefix(r.URL.Path, "/api/v1/internal/issues")
				supported := r.Method == http.MethodPost && (part == "" || part == "/authority" || strings.HasSuffix(part, "/comments") || strings.HasSuffix(part, "/show"))
				if r.Method == http.MethodPatch {
					identifier := strings.TrimPrefix(part, "/")
					supported = identifier != "" && !strings.Contains(identifier, "/")
				}
				if !supported {
					replyError(w, 403, "chat_issue_action_not_supported")
					return
				}
			}
			r = r.WithContext(runauthority.WithOriginID(r.Context(), id))
		}
		next.ServeHTTP(w, r)
	})
}
