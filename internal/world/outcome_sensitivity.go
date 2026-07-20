package world

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// SensitivityForMutations returns the strictest sensitivity explicitly carried
// by an outcome body. Episode uses it before the first persistence attempt so a
// failed secret write cannot fall back to a public outcome journal entry.
func SensitivityForMutations(mutations []Mutation) MemorySensitivity {
	result := MemoryPublic
	for _, mutation := range mutations {
		if sensitivity, ok := mutationBodySensitivity(mutation); ok {
			result = stricterMemorySensitivity(result, sensitivity)
		}
	}
	return result
}

// ResolveOutcomeSensitivity returns the strictest classification carried by a
// mutation body or by an existing aggregate it targets. Episode calls this
// before its first write attempt so a later transaction rollback cannot make a
// protected summary fall back to a public journal row.
func (s *Store) ResolveOutcomeSensitivity(
	ctx context.Context,
	mutations []Mutation,
	initial MemorySensitivity,
) (MemorySensitivity, error) {
	if err := s.ensure(); err != nil {
		return MemoryPublic, err
	}
	return resolveOutcomeSensitivity(ctx, s.db, mutations, initial)
}

// resolveOutcomeSensitivity also considers existing mutation targets. This
// keeps correction reasons and outcome summaries protected when an operation
// touches a secret record but its body is empty (forget/restore/purge) or carries
// a less restrictive replacement classification.
func resolveOutcomeSensitivity(
	ctx context.Context,
	exec sqlExecer,
	mutations []Mutation,
	initial MemorySensitivity,
) (MemorySensitivity, error) {
	result := defaultSensitivity(initial)
	result = stricterMemorySensitivity(result, SensitivityForMutations(mutations))
	for _, mutation := range mutations {
		kind, id := mutationTargetAggregate(mutation)
		if id == "" {
			continue
		}
		var sensitivity MemorySensitivity
		var err error
		visibility := "1=1"
		var visibilityArgs []any
		access := DataAccessFromContext(ctx, UseToolSearch)
		if !access.AllOwners {
			visibility, visibilityArgs = worldMemoryVisibility(nil,
				access.Principal.SessionID, access.Principal.UserID, "")
		}
		args := append([]any{id}, visibilityArgs...)
		switch kind {
		case "memory":
			err = queryRowContext(ctx, exec,
				`SELECT sensitivity FROM memories WHERE id = ? AND `+visibility,
				args...).Scan(&sensitivity)
		case "commitment":
			err = queryRowContext(ctx, exec,
				`SELECT sensitivity FROM commitments WHERE id = ? AND `+visibility,
				args...).Scan(&sensitivity)
		default:
			continue
		}
		if err != nil {
			if err == sql.ErrNoRows {
				continue // the mutation itself returns the authoritative not-found error
			}
			return MemoryPublic, fmt.Errorf("read %s mutation sensitivity: %w", kind, err)
		}
		result = stricterMemorySensitivity(result, sensitivity)
	}
	return result, nil
}

func mutationBodySensitivity(mutation Mutation) (MemorySensitivity, bool) {
	switch mutation.Op {
	case "memory.remember", "memory.supersede", "journal.append", "fact.upsert", "commitment.create":
		var payload struct {
			Sensitivity MemorySensitivity `json:"sensitivity"`
		}
		if len(mutation.Body) == 0 || json.Unmarshal(mutation.Body, &payload) != nil {
			return MemorySecret, true
		}
		if payload.Sensitivity == "" {
			return MemoryPublic, true
		}
		switch payload.Sensitivity {
		case MemoryPublic, MemoryPrivate, MemorySecret:
			return payload.Sensitivity, true
		default:
			return MemorySecret, true
		}
	default:
		return "", false
	}
}

func mutationTargetAggregate(mutation Mutation) (kind, id string) {
	id = strings.TrimSpace(mutation.Target)
	switch mutation.Op {
	case "memory.remember":
		if id == "" {
			var record struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(mutation.Body, &record) == nil {
				id = strings.TrimSpace(record.ID)
			}
		}
		return "memory", id
	case "memory.supersede", "memory.restore", "memory.purge", "memory.forget", "fact.delete":
		return "memory", id
	case "fact.upsert":
		var entry struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(mutation.Body, &entry) == nil {
			id = strings.TrimSpace(entry.ID)
		}
		return "memory", id
	case "commitment.update":
		if id == "" {
			set, err := decodeUpdate(mutation.Body)
			if err == nil {
				id = stringFromUpdate(set, "id", "ID")
			}
		}
		return "commitment", id
	default:
		return "", ""
	}
}
