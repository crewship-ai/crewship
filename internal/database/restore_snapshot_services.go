package database

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/serviceconfig"
)

// SnapshotService is a service of a crew that stays stopped after a restore.
type SnapshotService struct {
	Workspace string `json:"workspace"`
	Crew      string `json:"crew"`
	Name      string `json:"service"`
	Reason    string `json:"reason"`

	crewID    string
	version   int64
	isStopped bool // already in the copy
}

func (s SnapshotService) String() string {
	return fmt.Sprintf("%s of crew %s in %s: %s", s.Name, s.Crew, s.Workspace, s.Reason)
}

const (
	serviceRemoved     = "removed since the snapshot"
	serviceStopped     = "stopped by a person"
	serviceChanged     = "its configuration changed since the snapshot"
	serviceWasStopped  = "already stopped in the snapshot"
	serviceNotRunning  = "not started now"
	serviceNotReadable = "the replaced database could not be read"
)

type serviceIntent struct {
	stopped bool
	version int64
}

// crewServices is what one crew declares and what was asked of it. The
// controller goes by intents and ignores the holds. A declared service without
// an intent starts with the next agent of the crew.
type crewServices struct {
	workspace, slug string
	deleted         bool
	stored          string            // services_json as it is stored, maybe encrypted
	declared        map[string]string // name to normalized declaration
	unreadable      error
	intents         map[string]serviceIntent
}

type serviceState struct {
	crews   map[string]*crewServices
	managed bool // the version has intents
	unknown bool // the database could not be read
}

type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func readServices(db querier) (serviceState, error) {
	state := serviceState{crews: map[string]*crewServices{}}
	columns, err := columnSet(db, "crews")
	if err != nil || !columns["services_json"] {
		return state, err
	}
	rows, err := db.Query(`SELECT c.id,COALESCE(w.name,''),c.slug,c.deleted_at IS NOT NULL,COALESCE(c.services_json,'') FROM crews c LEFT JOIN workspaces w ON w.id=c.workspace_id`)
	if err != nil {
		return state, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		crew := &crewServices{intents: map[string]serviceIntent{}}
		if err := rows.Scan(&id, &crew.workspace, &crew.slug, &crew.deleted, &crew.stored); err != nil {
			return state, err
		}
		crew.declared, crew.unreadable = declaredServices(crew.stored)
		state.crews[id] = crew
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return state, err
	}
	if columns, err = columnSet(db, "service_runtime_intents"); err != nil || len(columns) == 0 {
		return state, err
	}
	state.managed = true
	intents, err := db.Query(`SELECT crew_id,service_name,desired_state<>'running',version FROM service_runtime_intents`)
	if err != nil {
		return state, err
	}
	defer intents.Close()
	for intents.Next() {
		var crew, name string
		var intent serviceIntent
		if err := intents.Scan(&crew, &name, &intent.stopped, &intent.version); err != nil {
			return state, err
		}
		if state.crews[crew] != nil {
			state.crews[crew].intents[name] = intent
		}
	}
	return state, intents.Err()
}

// declaredServices reads services_json by name. An upgrade can encrypt it or
// write it in another order, which changes nothing about a service. The errors
// never repeat the content.
func declaredServices(body string) (map[string]string, error) {
	plain, err := serviceconfig.Open(body)
	if err != nil {
		return nil, errors.New("its services are encrypted and could not be opened. Run this command with the ENCRYPTION_KEY of the server")
	}
	declared := map[string]string{}
	if strings.TrimSpace(plain) == "" {
		return declared, nil
	}
	var items []json.RawMessage
	if json.Unmarshal([]byte(plain), &items) != nil {
		return nil, errors.New("the declaration of its services cannot be read")
	}
	for _, item := range items {
		var service struct {
			Name string `json:"name"`
		}
		var fields map[string]any
		decoder := json.NewDecoder(bytes.NewReader(item))
		decoder.UseNumber()
		if json.Unmarshal(item, &service) != nil || decoder.Decode(&fields) != nil || service.Name == "" {
			return nil, errors.New("the declaration of its services cannot be read")
		}
		if _, twice := declared[service.Name]; twice {
			return nil, errors.New("it declares two services with one name")
		}
		normalized, err := json.Marshal(fields)
		if err != nil {
			return nil, errors.New("the declaration of its services cannot be read")
		}
		declared[service.Name] = string(normalized)
	}
	return declared, nil
}

// planServices says which services of the snapshot have to stay stopped. One
// goes on only when it is the same service now and nobody stopped it on either
// side; one that starts with an agent stays so under the same condition. What
// is stored alike did not change, so that needs no key.
func planServices(now, old serviceState) ([]SnapshotService, error) {
	var stop []SnapshotService
	for id, was := range old.crews {
		if was.deleted {
			continue // the server starts nothing for it
		}
		is := now.crews[id]
		here := is != nil && !is.deleted
		same := here && is.stored == was.stored
		unreadable := was.unreadable
		if unreadable == nil && here {
			unreadable = is.unreadable
		}
		if unreadable != nil && !same {
			return nil, fmt.Errorf("services of crew %s in %s cannot be compared: %w", was.slug, was.workspace, unreadable)
		}
		names := map[string]bool{}
		for name := range was.declared {
			names[name] = true
		}
		for name, intent := range was.intents {
			if !intent.stopped {
				names[name] = true
			}
		}
		if unreadable != nil { // stored alike: these are all that could need a stop
			for name, intent := range is.intents {
				if intent.stopped {
					names[name] = true
				}
			}
		}
		for name := range names {
			intent, managed := was.intents[name]
			service := SnapshotService{Workspace: was.workspace, Crew: was.slug, Name: name, crewID: id, version: intent.version, isStopped: managed && intent.stopped}
			switch {
			case now.unknown:
				service.Reason = serviceNotReadable
			case !here:
				service.Reason = serviceRemoved
			default:
				today, asked := is.intents[name]
				declaration, declared := is.declared[name]
				service.version = max(service.version, today.version)
				switch {
				case !same && !declared:
					service.Reason = serviceRemoved
				case asked && today.stopped:
					service.Reason = serviceStopped
				case !same && declaration != was.declared[name]:
					service.Reason = serviceChanged
				case service.isStopped:
					service.Reason = serviceWasStopped
				case managed && !asked:
					service.Reason = serviceNotRunning
				default:
					continue
				}
			}
			stop = append(stop, service)
		}
	}
	slices.SortFunc(stop, func(a, b SnapshotService) int {
		return strings.Compare(a.String()+a.crewID, b.String()+b.crewID)
	})
	if len(stop) > 0 && !old.managed {
		return nil, fmt.Errorf("the version of the snapshot cannot keep a service stopped, and it could start: %s", stop[0])
	}
	return stop, nil
}

// stopServices writes the stop the way the server does it. The version goes
// above both sides, so a page that is still open cannot start the service.
func stopServices(tx *sql.Tx, now serviceState, stop []SnapshotService, stamp string) error {
	for _, service := range stop {
		if _, err := tx.Exec(`INSERT INTO service_runtime_intents(id,crew_id,service_name,desired_state,version,updated_at) VALUES('s_'||lower(hex(randomblob(12))),?,?,'stopped',?,?)
			ON CONFLICT(crew_id,service_name) DO UPDATE SET desired_state='stopped',version=excluded.version,observed_state='pending',last_error='',lease_owner='',lease_until='',next_attempt_at='',updated_at=excluded.updated_at`,
			service.crewID, service.Name, service.version+1, stamp); err != nil {
			return fmt.Errorf("stop service %s: %w", service, err)
		}
	}
	// Read the result back, as for the other work.
	after, err := readServices(tx)
	if err != nil {
		return fmt.Errorf("check services: %w", err)
	}
	left, err := planServices(now, after)
	if err != nil {
		return err
	}
	for _, service := range left {
		if !service.isStopped {
			return fmt.Errorf("service %s would still start", service)
		}
	}
	return nil
}
