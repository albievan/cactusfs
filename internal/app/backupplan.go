package app

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports"
)

// backupPlansResource is what the list of backup plans is, to the
// authorizer.
const backupPlansResource = "backup-plans"

// NextRunsShown is how many of a plan's next runs are shown.
const NextRunsShown = 5

// BackupPlanService holds the use cases that define what is backed up,
// where to and when (PLAN BQ.13, ADR-0058 items 2, 9 and 10). Every one
// passes the authorizer first; every change carries its audit record.
//
// A plan's zone is looked up here, where the plan is proposed, with the
// node's zone database (backup.Plan.CheckZone): what Raft applies checks
// the zone's name only, so that members whose databases differ never
// decide apart. Its next runs are computed here too, for showing.
type BackupPlanService struct {
	store   ports.BackupStore
	authz   ports.Authorizer
	auditor *Auditor
	clock   ports.Clock
	zones   backup.ZoneLookup
}

// BackupPlanServiceConfig lists what a BackupPlanService depends on.
type BackupPlanServiceConfig struct {
	Store   ports.BackupStore
	Authz   ports.Authorizer
	Auditor *Auditor
	Clock   ports.Clock
	// Zones finds a zone by its IANA name; nil is time.LoadLocation.
	Zones backup.ZoneLookup
}

// NewBackupPlanService returns a BackupPlanService.
func NewBackupPlanService(cfg BackupPlanServiceConfig) *BackupPlanService {
	zones := cfg.Zones
	if zones == nil {
		zones = time.LoadLocation
	}
	return &BackupPlanService{store: cfg.Store, authz: cfg.Authz, auditor: cfg.Auditor, clock: cfg.Clock, zones: zones}
}

// ShownBackupPlan is a plan with its next runs: when its schedule starts
// the next NextRunsShown backups, none without a schedule or while it is
// disabled.
type ShownBackupPlan struct {
	backup.Plan
	NextRuns []time.Time
}

// allow asks the authorizer and returns the audit record of the action.
func (s *BackupPlanService) allow(ctx context.Context, p iam.Principal, action iam.Action, resource string) (audit.Record, error) {
	r := iam.Resource{Admin: resource}
	if err := s.authz.Authorize(ctx, iam.Request{Principal: p, Action: action, Resource: r}); err != nil {
		return audit.Record{}, err
	}
	return s.auditor.Record(p, action, r, audit.Succeeded, nil), nil
}

// shown returns a plan with its next runs from now.
func (s *BackupPlanService) shown(p backup.Plan) ShownBackupPlan {
	out := ShownBackupPlan{Plan: p, NextRuns: []time.Time{}}
	if !p.Enabled {
		return out
	}
	schedule, ok, err := p.ParsedSchedule(s.zones)
	if err != nil || !ok {
		// A zone this node's database does not know shows no next run;
		// the leader, which proposes the runs, may know it.
		return out
	}
	out.NextRuns = schedule.Upcoming(s.clock.Now(), NextRunsShown)
	return out
}

// List returns every plan in name order, with its next runs.
func (s *BackupPlanService) List(ctx context.Context, p iam.Principal) ([]ShownBackupPlan, error) {
	if _, err := s.allow(ctx, p, iam.ActionListBackupPlans, backupPlansResource); err != nil {
		return nil, fmt.Errorf("backupplan.List: %w", err)
	}
	plans, err := s.store.ListBackupPlans(ctx)
	if err != nil {
		return nil, fmt.Errorf("backupplan.List: %w", err)
	}
	out := make([]ShownBackupPlan, len(plans))
	for i, plan := range plans {
		out[i] = s.shown(plan)
	}
	return out, nil
}

// Get returns a plan with its next runs.
func (s *BackupPlanService) Get(ctx context.Context, p iam.Principal, name string) (ShownBackupPlan, error) {
	if _, err := s.allow(ctx, p, iam.ActionGetBackupPlan, backup.PlanResource(name)); err != nil {
		return ShownBackupPlan{}, fmt.Errorf("backupplan.Get: %w", err)
	}
	plan, err := s.store.GetBackupPlan(ctx, name)
	if err != nil {
		return ShownBackupPlan{}, fmt.Errorf("backupplan.Get: %w", err)
	}
	return s.shown(plan), nil
}

// Put defines a plan, or changes one. The plan is judged by its own rules
// and its zone found before it is proposed; the store admits it against the
// destinations (backup.AdmitPlan). The error wraps domain.ErrInvalidArgument
// for a plan that breaks its rules or a zone that is not known, and
// domain.ErrEntityNotFound for a destination that is not there.
func (s *BackupPlanService) Put(ctx context.Context, p iam.Principal, plan backup.Plan) (ShownBackupPlan, error) {
	record, err := s.allow(ctx, p, iam.ActionPutBackupPlan, backup.PlanResource(plan.Name))
	if err != nil {
		return ShownBackupPlan{}, fmt.Errorf("backupplan.Put: %w", err)
	}
	plan = plan.Normalized()
	plan.CreatedAt, plan.UpdatedAt = time.Time{}, time.Time{}
	if err := plan.Validate(); err != nil {
		return ShownBackupPlan{}, fmt.Errorf("backupplan.Put: %w", err)
	}
	if err := plan.CheckZone(s.zones); err != nil {
		return ShownBackupPlan{}, fmt.Errorf("backupplan.Put: %w", err)
	}
	_, err = s.store.GetBackupPlan(ctx, plan.Name)
	exists := err == nil
	if err != nil && !errors.Is(err, domain.ErrEntityNotFound) {
		return ShownBackupPlan{}, fmt.Errorf("backupplan.Put: %w", err)
	}
	details := map[string]string{
		"created": strconv.FormatBool(!exists), "data_destination": plan.DataDestination,
		"config_destination": plan.ConfigDestination, "enabled": strconv.FormatBool(plan.Enabled),
	}
	committed, err := s.store.PutBackupPlan(ctx, plan, withDetails(record, details))
	if err != nil {
		return ShownBackupPlan{}, fmt.Errorf("backupplan.Put: %w", err)
	}
	return s.shown(committed), nil
}

// Delete removes a plan. Its backups stay, and are deleted only by hand.
// The error wraps domain.ErrEntityInUse while a backup of it has not ended.
func (s *BackupPlanService) Delete(ctx context.Context, p iam.Principal, name string) error {
	record, err := s.allow(ctx, p, iam.ActionDeleteBackupPlan, backup.PlanResource(name))
	if err != nil {
		return fmt.Errorf("backupplan.Delete: %w", err)
	}
	if err := s.store.DeleteBackupPlan(ctx, name, record); err != nil {
		return fmt.Errorf("backupplan.Delete: %w", err)
	}
	return nil
}
