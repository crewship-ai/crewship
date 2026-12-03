package chatbridge

import (
	"fmt"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

func chatOutputFailure(err *orchestrator.RunOutputError, language string) (status string, message string, fields map[string]any) {
	fields = map[string]any{"code": err.Reason, "reason": err.Reason}
	primary, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(language)), "-")
	czech := primary == "cs" || primary == "czech"
	switch err.Reason {
	case orchestrator.RunOutputDeadline:
		fields["deadline_source"] = err.DeadlineSource
		if err.DeadlineSource == orchestrator.RunDeadlineParent {
			if czech {
				return "TIMEOUT", "Vypršel časový limit požadavku.", fields
			}
			return "TIMEOUT", "The request reached its time limit.", fields
		}
		seconds := int(err.Limit / time.Second)
		fields["timeout_seconds"] = seconds
		limit := fmt.Sprintf("%d s", seconds)
		if seconds >= 60 && seconds%60 == 0 {
			limit = fmt.Sprintf("%d min", seconds/60)
		}
		if czech {
			return "TIMEOUT", fmt.Sprintf("Agent překročil časový limit (%s). Zvyšte limit v nastavení agenta.", limit), fields
		}
		return "TIMEOUT", fmt.Sprintf("The agent exceeded its time limit (%s). Increase the limit in the agent settings.", limit), fields
	case orchestrator.RunOutputReader:
		if czech {
			return "FAILED", "Spojení se přerušilo při čtení odpovědi agenta.", fields
		}
		return "FAILED", "The connection stopped while reading the agent’s response.", fields
	case orchestrator.RunOutputCanceled:
		if czech {
			return "FAILED", "Čtení odpovědi agenta bylo zrušeno před potvrzením výsledku.", fields
		}
		return "FAILED", "Reading the agent’s response was canceled before the result was confirmed.", fields
	default:
		if czech {
			return "FAILED", "Agent skončil před odesláním finálního výsledku.", fields
		}
		return "FAILED", "The agent exited before sending its final result.", fields
	}
}
