package handlers

import (
	"errors"
	"net/http"
	"time"

	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// stackBusyResponse is the 409 body for a stack another operation holds.
type stackBusyResponse struct {
	Error     string    `json:"error"`
	Code      string    `json:"code"`
	Operation string    `json:"operation"`
	Since     time.Time `json:"since"`
}

// lockStack takes the stack lock for a user action. On a busy stack it
// answers 409 with the operation that holds it and returns ok=false;
// only for a cleanup after a crash it waits a little.
func (h *Handlers) lockStack(w http.ResponseWriter, r *http.Request, hostID, stack, op string) (release func(), ok bool) {
	release, err := h.StackLocks.TryLockAfterCleanup(r.Context(), stacklock.HostKey(hostID, stack), op)
	if err != nil {
		writeStackBusy(w, err)
		return nil, false
	}
	return release, true
}

// writeStackBusy answers 409 when err says a stack is busy.
func writeStackBusy(w http.ResponseWriter, err error) bool {
	var busy *stacklock.BusyError
	if !errors.As(err, &busy) {
		return false
	}
	writeJSON(w, http.StatusConflict, stackBusyResponse{
		Error:     err.Error(),
		Code:      "stack_busy",
		Operation: busy.Operation,
		Since:     busy.Since.UTC(),
	})
	return true
}

// refuseMigrating answers 409 migration_active while stack has a
// migration that is not finished. Call it with the stack lock held: a
// migration takes the lock before it records itself, so either the
// lock or this check refuses.
func (h *Handlers) refuseMigrating(w http.ResponseWriter, r *http.Request, stack string) bool {
	if h.Migrations == nil {
		return false
	}
	active, err := h.Migrations.Store().HasActive(r.Context(), stack)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return true
	}
	if !active {
		return false
	}
	writeMigrationActive(w)
	return true
}

// guardStack takes the lock of stack on the target scope checks use for it
// and refuses an unfinished migration. On ok=false the answer is written.
func (h *Handlers) guardStack(w http.ResponseWriter, r *http.Request, stack, op string) (release func(), ok bool) {
	var target stacks.Target
	if h.Deployments != nil {
		var err error
		if target, err = h.Deployments.TargetOf(r.Context(), stack); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return nil, false
		}
	}
	if target.Kind != stacks.TargetCluster {
		return h.guardStackOn(w, r, target.ID, stack, op)
	}
	release, err := h.StackLocks.TryLock(stacklock.ClusterKey(target.ID, stack), op)
	if err != nil {
		writeStackBusy(w, err)
		return nil, false
	}
	if h.refuseMigrating(w, r, stack) {
		release()
		return nil, false
	}
	return release, true
}

// guardStackOn is guardStack for a stack whose host is known.
func (h *Handlers) guardStackOn(w http.ResponseWriter, r *http.Request, hostID, stack, op string) (release func(), ok bool) {
	release, ok = h.lockStack(w, r, hostID, stack, op)
	if !ok {
		return nil, false
	}
	if h.refuseMigrating(w, r, stack) {
		release()
		return nil, false
	}
	return release, true
}

// writeMigrationConflict answers 409 for a stack another operation or an
// unfinished migration holds.
func writeMigrationConflict(w http.ResponseWriter, err error) bool {
	if errors.Is(err, migration.ErrMigrationActive) {
		writeMigrationActive(w)
		return true
	}
	return writeStackBusy(w, err)
}

// writeMigrationActive answers 409 migration_active with the text of
// migration.ErrMigrationActive.
func writeMigrationActive(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "the stack has a migration or migration rollback that has not finished; try again once it has")
}
