package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/ports"
)

// --- backups and restores (ADR-0058) ---
//
// Each operation hands its request to its use case, which authorizes,
// audits and decides; nothing of either is here. An operation whose use
// case this node was not given answers 501 (notYet).

// backupDestinations returns the use case of destinations, or 501.
func (o *operations) backupDestinations() (*app.BackupDestinationService, error) {
	if o.h.cfg.BackupDestinations == nil {
		return nil, notYet("backup destinations")
	}
	return o.h.cfg.BackupDestinations, nil
}

// backupPlans returns the use case of plans, or 501.
func (o *operations) backupPlans() (*app.BackupPlanService, error) {
	if o.h.cfg.BackupPlans == nil {
		return nil, notYet("backup plans")
	}
	return o.h.cfg.BackupPlans, nil
}

// backups returns the use case of runs, or 501.
func (o *operations) backups() (*app.BackupScheduler, error) {
	if o.h.cfg.Backups == nil {
		return nil, notYet("backups")
	}
	return o.h.cfg.Backups, nil
}

// restores returns the use case of restores, or 501.
func (o *operations) restores() (*app.RestoreService, error) {
	if o.h.cfg.Restores == nil {
		return nil, notYet("restores")
	}
	return o.h.cfg.Restores, nil
}

// ListBackupDestinations implements api.StrictServerInterface (listBackupDestinations).
func (o *operations) ListBackupDestinations(ctx context.Context, _ api.ListBackupDestinationsRequestObject) (api.ListBackupDestinationsResponseObject, error) {
	dests, err := o.backupDestinations()
	if err != nil {
		return nil, err
	}
	list, err := dests.List(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListBackupDestinations200JSONResponse, 0, len(list))
	for _, d := range list {
		out = append(out, backupDestinationOf(d))
	}
	return out, nil
}

// GetBackupDestination implements api.StrictServerInterface (getBackupDestination).
func (o *operations) GetBackupDestination(ctx context.Context, request api.GetBackupDestinationRequestObject) (api.GetBackupDestinationResponseObject, error) {
	dests, err := o.backupDestinations()
	if err != nil {
		return nil, err
	}
	d, err := dests.Get(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	return api.GetBackupDestination200JSONResponse(backupDestinationOf(d)), nil
}

// PutBackupDestination implements api.StrictServerInterface (putBackupDestination).
// The recovery key of a repository this call made is in this answer only:
// the answer kept for a repeat of the request is kept without it
// (keptAnswer).
func (o *operations) PutBackupDestination(ctx context.Context, request api.PutBackupDestinationRequestObject) (api.PutBackupDestinationResponseObject, error) {
	dests, err := o.backupDestinations()
	if err != nil {
		return nil, err
	}
	b := request.Body
	if b == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	in := app.BackupDestinationInput{
		Name: request.Name, Kind: backup.DestinationKind(b.Kind), Purpose: backup.Purpose(b.Purpose), Endpoint: optional(b.Endpoint),
		Region: optional(b.Region), Bucket: optional(b.Bucket), Prefix: optional(b.Prefix), AccessKeyID: optional(b.AccessKeyId),
		SecretKey: optional(b.SecretKey), Dir: optional(b.Dir),
	}
	if b.CaPem != nil {
		in.CAPEM = []byte(*b.CaPem)
	}
	if b.ObjectLock != nil {
		in.Lock, in.LockDays = backup.LockMode(b.ObjectLock.Mode), b.ObjectLock.Days
	}
	result, err := dests.Put(ctx, who(ctx), in)
	if err != nil {
		return nil, err
	}
	return api.PutBackupDestination200JSONResponse{
		Destination: backupDestinationOf(result.Destination), RecoveryKey: stringOrNil(result.RecoveryKey),
	}, nil
}

// DeleteBackupDestination implements api.StrictServerInterface (deleteBackupDestination).
func (o *operations) DeleteBackupDestination(ctx context.Context, request api.DeleteBackupDestinationRequestObject) (api.DeleteBackupDestinationResponseObject, error) {
	dests, err := o.backupDestinations()
	if err != nil {
		return nil, err
	}
	if err := dests.Delete(ctx, who(ctx), request.Name); err != nil {
		return nil, err
	}
	return api.DeleteBackupDestination204Response{}, nil
}

// TestBackupDestination implements api.StrictServerInterface (testBackupDestination).
// It is never answered from a kept answer (keyIgnored).
func (o *operations) TestBackupDestination(ctx context.Context, request api.TestBackupDestinationRequestObject) (api.TestBackupDestinationResponseObject, error) {
	dests, err := o.backupDestinations()
	if err != nil {
		return nil, err
	}
	result, err := dests.Test(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	out := api.TestBackupDestination200JSONResponse{Ok: result.OK, Node: stringOrNil(result.Node)}
	out.Capabilities.ObjectLock, out.Capabilities.ReadOnlyFiles = result.Capabilities.ObjectLock, result.Capabilities.ReadOnlyFiles
	if result.Class != "" {
		class := api.BackupFailureClass(result.Class)
		out.Class = &class
	}
	return out, nil
}

// ConnectBackupRepository implements api.StrictServerInterface (connectBackupRepository).
func (o *operations) ConnectBackupRepository(ctx context.Context, request api.ConnectBackupRepositoryRequestObject) (api.ConnectBackupRepositoryResponseObject, error) {
	dests, err := o.backupDestinations()
	if err != nil {
		return nil, err
	}
	key := ""
	if request.Body != nil {
		key = optional(request.Body.RecoveryKey)
	}
	d, err := dests.Connect(ctx, who(ctx), request.Name, key)
	if err != nil {
		return nil, err
	}
	return api.ConnectBackupRepository200JSONResponse(backupDestinationOf(d)), nil
}

// ImportBackups implements api.StrictServerInterface (importBackups).
func (o *operations) ImportBackups(ctx context.Context, request api.ImportBackupsRequestObject) (api.ImportBackupsResponseObject, error) {
	dests, err := o.backupDestinations()
	if err != nil {
		return nil, err
	}
	result, err := dests.Import(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	ids := func(in []string) []string {
		if in == nil {
			return []string{}
		}
		return in
	}
	return api.ImportBackups200JSONResponse{
		Imported: ids(result.Imported), Known: ids(result.Known), Tombstoned: ids(result.Tombstoned), Corrupt: ids(result.Corrupt),
		KnownCount: result.KnownCount, TombstonedCount: result.TombstonedCount, CorruptCount: result.CorruptCount,
		Truncated: result.Truncated,
	}, nil
}

// ListBackupPlans implements api.StrictServerInterface (listBackupPlans).
func (o *operations) ListBackupPlans(ctx context.Context, _ api.ListBackupPlansRequestObject) (api.ListBackupPlansResponseObject, error) {
	plans, err := o.backupPlans()
	if err != nil {
		return nil, err
	}
	list, err := plans.List(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListBackupPlans200JSONResponse, 0, len(list))
	for _, p := range list {
		out = append(out, backupPlanOf(p))
	}
	return out, nil
}

// GetBackupPlan implements api.StrictServerInterface (getBackupPlan).
func (o *operations) GetBackupPlan(ctx context.Context, request api.GetBackupPlanRequestObject) (api.GetBackupPlanResponseObject, error) {
	plans, err := o.backupPlans()
	if err != nil {
		return nil, err
	}
	p, err := plans.Get(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	return api.GetBackupPlan200JSONResponse(backupPlanOf(p)), nil
}

// PutBackupPlan implements api.StrictServerInterface (putBackupPlan). A plan
// with a schedule that does not say whether it is enabled is: its schedule
// starts backups. One without a schedule is started only when asked.
func (o *operations) PutBackupPlan(ctx context.Context, request api.PutBackupPlanRequestObject) (api.PutBackupPlanResponseObject, error) {
	plans, err := o.backupPlans()
	if err != nil {
		return nil, err
	}
	b := request.Body
	if b == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	plan := backup.Plan{
		Name: request.Name, DataDestination: optional(b.DataDestination), ConfigDestination: optional(b.ConfigDestination),
		Buckets: optional(b.Buckets), Schedule: optional(b.Schedule), Zone: optional(b.Zone), Enabled: optional(b.Enabled) || (b.Enabled == nil && optional(b.Schedule) != ""),
		RateMiB: optional(b.RateMib), Concurrency: optional(b.Concurrency), Verify: backup.VerifyMode(optional(b.Verify)),
	}
	if r := b.Retention; r != nil {
		plan.Retention = backup.Retention{
			KeepLast: optional(r.KeepLast), KeepDaily: optional(r.KeepDaily), KeepWeekly: optional(r.KeepWeekly),
			KeepMonthly: optional(r.KeepMonthly), MinAge: time.Duration(optional(r.MinAgeSeconds)) * time.Second,
		}
	}
	shown, err := plans.Put(ctx, who(ctx), plan)
	if err != nil {
		return nil, err
	}
	return api.PutBackupPlan200JSONResponse(backupPlanOf(shown)), nil
}

// DeleteBackupPlan implements api.StrictServerInterface (deleteBackupPlan).
func (o *operations) DeleteBackupPlan(ctx context.Context, request api.DeleteBackupPlanRequestObject) (api.DeleteBackupPlanResponseObject, error) {
	plans, err := o.backupPlans()
	if err != nil {
		return nil, err
	}
	if err := plans.Delete(ctx, who(ctx), request.Name); err != nil {
		return nil, err
	}
	return api.DeleteBackupPlan204Response{}, nil
}

// StartBackup implements api.StrictServerInterface (startBackup).
func (o *operations) StartBackup(ctx context.Context, request api.StartBackupRequestObject) (api.StartBackupResponseObject, error) {
	runs, err := o.backups()
	if err != nil {
		return nil, err
	}
	r, err := runs.StartNow(ctx, who(ctx), request.Name)
	if err != nil {
		return nil, err
	}
	return api.StartBackup202JSONResponse(backupRunOf(r)), nil
}

// ListBackups implements api.StrictServerInterface (listBackups).
func (o *operations) ListBackups(ctx context.Context, request api.ListBackupsRequestObject) (api.ListBackupsResponseObject, error) {
	runs, err := o.backups()
	if err != nil {
		return nil, err
	}
	list, err := runs.List(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListBackups200JSONResponse, 0, len(list))
	for _, r := range list {
		if request.Params.Plan != nil && r.Plan != *request.Params.Plan {
			continue
		}
		if request.Params.State != nil && string(r.State) != string(*request.Params.State) {
			continue
		}
		out = append(out, backupRunOf(r))
	}
	return out, nil
}

// GetBackup implements api.StrictServerInterface (getBackup).
func (o *operations) GetBackup(ctx context.Context, request api.GetBackupRequestObject) (api.GetBackupResponseObject, error) {
	runs, err := o.backups()
	if err != nil {
		return nil, err
	}
	r, err := runs.Get(ctx, who(ctx), request.Id)
	if err != nil {
		return nil, err
	}
	return api.GetBackup200JSONResponse(backupRunOf(r)), nil
}

// DeleteBackup implements api.StrictServerInterface (deleteBackup). The
// password is the use case's to judge, with the session it is typed into.
func (o *operations) DeleteBackup(ctx context.Context, request api.DeleteBackupRequestObject) (api.DeleteBackupResponseObject, error) {
	if o.h.cfg.BackupPruner == nil {
		return nil, notYet("deleteBackup")
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	info := infoOf(ctx)
	err := o.h.cfg.BackupPruner.Delete(ctx, info.principal, info.token, optional(request.Body.Password), request.Id)
	if errors.Is(err, domain.ErrCredentialNotFound) && errors.Is(err, domain.ErrTooManyAttempts) {
		// This request ended the session, for too many wrong passwords:
		// 401, and the browser forgets its cookie, as at /session/unlock.
		info.sessionEnded = true
	}
	if err != nil {
		return nil, err
	}
	return api.DeleteBackup204Response{}, nil
}

// CancelBackup implements api.StrictServerInterface (cancelBackup).
func (o *operations) CancelBackup(ctx context.Context, request api.CancelBackupRequestObject) (api.CancelBackupResponseObject, error) {
	runs, err := o.backups()
	if err != nil {
		return nil, err
	}
	r, err := runs.Cancel(ctx, who(ctx), request.Id)
	if err != nil {
		return nil, err
	}
	return api.CancelBackup200JSONResponse(backupRunOf(r)), nil
}

// VerifyBackup implements api.StrictServerInterface (verifyBackup): the
// verification goes on in the background.
func (o *operations) VerifyBackup(ctx context.Context, request api.VerifyBackupRequestObject) (api.VerifyBackupResponseObject, error) {
	if o.h.cfg.BackupVerifier == nil {
		return nil, notYet("verifyBackup")
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	r, err := o.h.cfg.BackupVerifier.Start(ctx, who(ctx), request.Id, backup.VerifyMode(request.Body.Mode))
	if err != nil {
		return nil, err
	}
	return api.VerifyBackup202JSONResponse(backupRunOf(r)), nil
}

// BrowseBackup implements api.StrictServerInterface (browseBackup).
func (o *operations) BrowseBackup(ctx context.Context, request api.BrowseBackupRequestObject) (api.BrowseBackupResponseObject, error) {
	if o.h.cfg.BackupBrowser == nil {
		return nil, notYet("browseBackup")
	}
	q := ports.BackupBrowseQuery{
		Backup: request.Id, Bucket: optional(request.Params.Bucket), Prefix: optional(request.Params.Prefix),
		After: optional(request.Params.After), Limit: optional(request.Params.Limit),
	}
	page, err := o.h.cfg.BackupBrowser.Browse(ctx, who(ctx), q)
	if err != nil {
		return nil, err
	}
	out := api.BrowseBackup200JSONResponse{
		Next: stringOrNil(page.Next), Buckets: make([]api.BackupContentsBucket, 0, len(page.Buckets)),
		Versions: make([]api.BackupContentsVersion, 0, len(page.Versions)),
	}
	for _, b := range page.Buckets {
		out.Buckets = append(out.Buckets, api.BackupContentsBucket{Bytes: b.Bytes, Name: b.Name, Versions: b.Versions})
	}
	for _, v := range page.Versions {
		entry := api.BackupContentsVersion{
			DeleteMarker: v.DeleteMarker, Etag: stringOrNil(v.ETag), Key: v.Key, Latest: v.Latest, ModifiedAt: v.ModifiedAt, VersionId: v.VersionID,
		}
		if !v.DeleteMarker {
			size := v.Size
			entry.Size = &size
		}
		out.Versions = append(out.Versions, entry)
	}
	return out, nil
}

// ListRestores implements api.StrictServerInterface (listRestores).
func (o *operations) ListRestores(ctx context.Context, _ api.ListRestoresRequestObject) (api.ListRestoresResponseObject, error) {
	restores, err := o.restores()
	if err != nil {
		return nil, err
	}
	list, err := restores.List(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := make(api.ListRestores200JSONResponse, 0, len(list))
	for _, r := range list {
		out = append(out, restoreOf(r))
	}
	return out, nil
}

// StartRestore implements api.StrictServerInterface (startRestore): a dry
// run answers with what the restore would do; otherwise the restore starts.
func (o *operations) StartRestore(ctx context.Context, request api.StartRestoreRequestObject) (api.StartRestoreResponseObject, error) {
	restores, err := o.restores()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	started, err := restores.Start(ctx, who(ctx), restoreRequestFrom(*request.Body))
	if err != nil {
		return nil, err
	}
	if started.Restore == nil {
		return api.StartRestore200JSONResponse(restoreDryRunOf(started.Report)), nil
	}
	return api.StartRestore202JSONResponse(restoreOf(*started.Restore)), nil
}

// GetRestore implements api.StrictServerInterface (getRestore).
func (o *operations) GetRestore(ctx context.Context, request api.GetRestoreRequestObject) (api.GetRestoreResponseObject, error) {
	restores, err := o.restores()
	if err != nil {
		return nil, err
	}
	r, err := restores.Get(ctx, who(ctx), request.Id)
	if err != nil {
		return nil, err
	}
	return api.GetRestore200JSONResponse(restoreOf(r)), nil
}

// CancelRestore implements api.StrictServerInterface (cancelRestore).
func (o *operations) CancelRestore(ctx context.Context, request api.CancelRestoreRequestObject) (api.CancelRestoreResponseObject, error) {
	restores, err := o.restores()
	if err != nil {
		return nil, err
	}
	r, err := restores.Cancel(ctx, who(ctx), request.Id)
	if err != nil {
		return nil, err
	}
	return api.CancelRestore200JSONResponse(restoreOf(r)), nil
}

// backupDestinationOf is a destination as the API shows it: never its
// secret, of which it says whether there is one.
func backupDestinationOf(d app.ShownBackupDestination) api.BackupDestination {
	out := api.BackupDestination{
		Name: d.Name, Kind: api.BackupDestinationKind(d.Kind), Purpose: api.BackupDestinationPurpose(d.Purpose),
		Endpoint: stringOrNil(d.Endpoint), Region: stringOrNil(d.Region), Bucket: stringOrNil(d.Bucket), Prefix: stringOrNil(d.Prefix),
		AccessKeyId: stringOrNil(d.AccessKeyID), SecretSet: d.SecretSet, Dir: stringOrNil(d.Dir), Connected: d.Connected,
		References: d.References, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt,
	}
	if d.Lock != backup.LockNone {
		out.ObjectLock = &api.BackupObjectLock{Mode: api.BackupObjectLockMode(d.Lock), Days: d.LockDays}
	}
	if len(d.CAPEM) > 0 {
		ca := string(d.CAPEM)
		out.CaPem = &ca
	}
	return out
}

// backupPlanOf is a plan as the API shows it.
func backupPlanOf(p app.ShownBackupPlan) api.BackupPlan {
	out := api.BackupPlan{
		Name: p.Name, DataDestination: stringOrNil(p.DataDestination), ConfigDestination: stringOrNil(p.ConfigDestination),
		Schedule: stringOrNil(p.Schedule), Zone: p.Zone, Enabled: p.Enabled, Concurrency: p.Concurrency,
		NextRuns: append([]time.Time{}, p.NextRuns...), CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
	if len(p.Buckets) > 0 {
		buckets := append([]string{}, p.Buckets...)
		out.Buckets = &buckets
	}
	if p.RateMiB != 0 {
		rate := p.RateMiB
		out.RateMib = &rate
	}
	if p.Verify != backup.VerifyNone {
		verify := api.BackupPlanVerify(p.Verify)
		out.Verify = &verify
	}
	if r := p.Retention; r != (backup.Retention{}) {
		minAge := int64(r.MinAge / time.Second)
		out.Retention = &api.BackupRetention{
			KeepLast: intOrNil(r.KeepLast), KeepDaily: intOrNil(r.KeepDaily), KeepWeekly: intOrNil(r.KeepWeekly),
			KeepMonthly: intOrNil(r.KeepMonthly),
		}
		if minAge != 0 {
			out.Retention.MinAgeSeconds = &minAge
		}
	}
	return out
}

// intOrNil is n, or nil for zero.
func intOrNil(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}

// int64OrNil is n, or nil for zero.
func int64OrNil(n int64) *int64 {
	if n == 0 {
		return nil
	}
	return &n
}

// backupClassOf is a class as the API shows it, or nil for none.
func backupClassOf(c backup.Class) *api.BackupFailureClass {
	if c == "" {
		return nil
	}
	class := api.BackupFailureClass(c)
	return &class
}

// backupRunOf is a backup run as the API shows it.
func backupRunOf(r backup.Run) api.BackupRun {
	s := r.Stats
	out := api.BackupRun{
		Id: r.ID, Plan: stringOrNil(r.Plan), DataDestination: stringOrNil(r.DataDestination),
		ConfigDestination: stringOrNil(r.ConfigDestination), Trigger: string(r.Trigger), Slot: timeOrNil(r.Slot),
		Initiator: r.Initiator, State: api.BackupRunState(r.State), CutTime: timeOrNil(r.CutTime),
		CancelRequested: r.CancelRequested, CancelledBy: stringOrNil(r.CancelledBy), Class: backupClassOf(r.Class),
		CreatedAt: r.CreatedAt, StartedAt: timeOrNil(r.StartedAt), EndedAt: timeOrNil(r.EndedAt),
		VerifiedAt: timeOrNil(r.VerifiedAt), VerifyClass: backupClassOf(r.VerifyClass),
		Stats: api.BackupRunStats{
			Buckets: int64OrNil(s.Buckets), Versions: int64OrNil(s.Versions), DeleteMarkers: int64OrNil(s.DeleteMarkers),
			Skipped: int64OrNil(s.Skipped), ConfigDocuments: int64OrNil(s.ConfigDocuments), BytesRead: int64OrNil(s.BytesRead),
			BytesUploaded: int64OrNil(s.BytesUploaded), BytesReused: int64OrNil(s.BytesReused),
			ChunksUploaded: int64OrNil(s.ChunksUploaded), ChunksReused: int64OrNil(s.ChunksReused),
			PagesUploaded: int64OrNil(s.PagesUploaded), PagesReused: int64OrNil(s.PagesReused),
		},
	}
	if r.State == backup.RunRunning {
		out.Holder = stringOrNil(r.Holder)
		if r.Phase != "" {
			phase := api.BackupRunPhase(r.Phase)
			out.Phase = &phase
		}
	}
	if r.VerifiedMode != backup.VerifyNone {
		mode := api.BackupRunVerifiedMode(r.VerifiedMode)
		out.VerifiedMode = &mode
	}
	return out
}

// restoreStatsOf is what a restore counts, as the API shows it.
func restoreStatsOf(s backup.RestoreStats) api.RestoreStats {
	return api.RestoreStats{
		Versions: int64OrNil(s.Versions), DeleteMarkers: int64OrNil(s.DeleteMarkers), Bytes: int64OrNil(s.Bytes),
		Skipped: int64OrNil(s.Skipped), Conflicts: int64OrNil(s.Conflicts), Corrupt: int64OrNil(s.Corrupt),
		Failed: int64OrNil(s.Failed), Entities: int64OrNil(s.Entities), Denied: int64OrNil(s.Denied),
	}
}

// restoreOf is a restore as the API shows it.
func restoreOf(r backup.Restore) api.Restore {
	out := api.Restore{
		Id: r.ID, Backup: r.Backup, Request: restoreRequestOf(r.Request), Initiator: r.Initiator, State: api.RestoreState(r.State),
		Stats: restoreStatsOf(r.Stats), CancelRequested: r.CancelRequested, CancelledBy: stringOrNil(r.CancelledBy),
		Class: backupClassOf(r.Class), CreatedAt: r.CreatedAt, EndedAt: timeOrNil(r.EndedAt),
	}
	if r.State == backup.RestoreRunning {
		out.Holder = stringOrNil(r.Holder)
	}
	return out
}

// restoreRequestFrom is a request as the use case takes it.
func restoreRequestFrom(b api.RestoreRequest) backup.RestoreRequest {
	q := backup.RestoreRequest{
		Kind: backup.RestoreKind(b.Kind), Backup: optional(b.Backup), At: optional(b.At),
		Mode: backup.RestoreMode(optional(b.Mode)), Conflict: backup.ConflictPolicy(optional(b.Conflict)),
		ObjectLock: backup.LockPolicy(optional(b.ObjectLock)), DryRun: optional(b.DryRun),
	}
	for _, s := range optional(b.Selections) {
		q.Selections = append(q.Selections, backup.Selection{Bucket: s.Bucket, Prefixes: optional(s.Prefixes), Target: optional(s.Target)})
	}
	for _, s := range optional(b.Sections) {
		q.Sections = append(q.Sections, backup.ConfigSection(s))
	}
	return q
}

// restoreRequestOf is a request as the API shows it.
func restoreRequestOf(q backup.RestoreRequest) api.RestoreRequest {
	out := api.RestoreRequest{Kind: api.RestoreRequestKind(q.Kind), Backup: stringOrNil(q.Backup), At: timeOrNil(q.At)}
	if q.DryRun {
		out.DryRun = &q.DryRun
	}
	if q.Mode != "" {
		mode := api.RestoreRequestMode(q.Mode)
		out.Mode = &mode
	}
	if q.Conflict != "" {
		conflict := api.RestoreRequestConflict(q.Conflict)
		out.Conflict = &conflict
	}
	if q.ObjectLock != "" {
		lock := api.RestoreRequestObjectLock(q.ObjectLock)
		out.ObjectLock = &lock
	}
	if len(q.Selections) > 0 {
		selections := make([]api.RestoreSelection, 0, len(q.Selections))
		for _, s := range q.Selections {
			sel := api.RestoreSelection{Bucket: s.Bucket, Target: stringOrNil(s.Target)}
			if len(s.Prefixes) > 0 {
				prefixes := append([]string{}, s.Prefixes...)
				sel.Prefixes = &prefixes
			}
			selections = append(selections, sel)
		}
		out.Selections = &selections
	}
	if len(q.Sections) > 0 {
		sections := make([]api.RestoreRequestSections, 0, len(q.Sections))
		for _, s := range q.Sections {
			sections = append(sections, api.RestoreRequestSections(s))
		}
		out.Sections = &sections
	}
	return out
}

// restoreDryRunOf is what a restore would do, as the API shows it: of a data
// restore each selection and their sum, of a configuration restore each
// change - the entities it would create counted as entities, those the
// deployment has as conflicts and those held back as skipped.
func restoreDryRunOf(report app.RestoreReport) api.RestoreDryRun {
	out := api.RestoreDryRun{Backup: report.Backup.ID}
	var stats backup.RestoreStats
	if report.Selections != nil {
		selections := make([]api.RestoreSelectionReport, 0, len(report.Selections))
		for _, s := range report.Selections {
			selections = append(selections, api.RestoreSelectionReport{
				Bucket: s.Bucket, Target: s.Target, TargetExists: s.TargetExists, CreatesTarget: s.CreatesTarget,
				Versions: s.Versions, DeleteMarkers: s.DeleteMarkers, Bytes: s.Bytes, Conflicts: s.Conflicts, Skipped: s.Skipped,
				Denied: s.Denied,
			})
			stats.Versions += s.Versions
			stats.DeleteMarkers += s.DeleteMarkers
			stats.Bytes += s.Bytes
			stats.Conflicts += s.Conflicts
			stats.Skipped += s.Skipped
			stats.Denied += s.Denied
		}
		out.Selections = &selections
	}
	out.Changes = make([]struct {
		Action  string                          `json:"action"`
		Entity  string                          `json:"entity"`
		Reason  *string                         `json:"reason,omitempty"`
		Section api.RestoreDryRunChangesSection `json:"section"`
	}, 0, len(report.Changes))
	for _, c := range report.Changes {
		out.Changes = append(out.Changes, struct {
			Action  string                          `json:"action"`
			Entity  string                          `json:"entity"`
			Reason  *string                         `json:"reason,omitempty"`
			Section api.RestoreDryRunChangesSection `json:"section"`
		}{Action: string(c.Action), Entity: c.Name, Reason: stringOrNil(c.Reason), Section: api.RestoreDryRunChangesSection(c.Section)})
		switch c.Action {
		case app.RestoreCreate:
			stats.Entities++
		case app.RestoreExists:
			stats.Conflicts++
		case app.RestoreHeldBack:
			stats.Skipped++
		}
	}
	out.Stats = restoreStatsOf(stats)
	return out
}

// keptAnswer is the answer of a request as it is kept for a repeat of it:
// that of a definition of a backup destination without the recovery key of
// the repository it made, which is in the first answer only (ADR-0058 item
// 5) - a repeat answers without it. Any other answer is kept as it is.
func keptAnswer(pattern string, status int, body []byte) []byte {
	if pattern != patternPutBackupDestination || status != 200 {
		return body
	}
	var result api.BackupDestinationPutResult
	if err := json.Unmarshal(body, &result); err != nil {
		// Not the answer of a definition: no key to take out. Kept as
		// nothing rather than as something that might hold one.
		return []byte("{}")
	}
	if result.RecoveryKey == nil {
		return body
	}
	result.RecoveryKey = nil
	var out bytes.Buffer
	if err := json.NewEncoder(&out).Encode(result); err != nil {
		return []byte("{}")
	}
	return out.Bytes()
}
