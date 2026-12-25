package adminapi

import (
	"context"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
)

// --- backups and restores (ADR-0058) ---
//
// The operations of backups are in the contract (PLAN BQ.1) and have no use
// case yet: their handlers are written with PLAN BQ.20, once the services of
// BQ.13 to BQ.19 are. Until then a caller that has authenticated is told 501,
// as for any operation this node was not given the use case for (notYet).

// ListBackupDestinations implements api.StrictServerInterface (listBackupDestinations).
func (o *operations) ListBackupDestinations(context.Context, api.ListBackupDestinationsRequestObject) (api.ListBackupDestinationsResponseObject, error) {
	return nil, notYet("listBackupDestinations")
}

// GetBackupDestination implements api.StrictServerInterface (getBackupDestination).
func (o *operations) GetBackupDestination(context.Context, api.GetBackupDestinationRequestObject) (api.GetBackupDestinationResponseObject, error) {
	return nil, notYet("getBackupDestination")
}

// PutBackupDestination implements api.StrictServerInterface (putBackupDestination).
func (o *operations) PutBackupDestination(context.Context, api.PutBackupDestinationRequestObject) (api.PutBackupDestinationResponseObject, error) {
	return nil, notYet("putBackupDestination")
}

// DeleteBackupDestination implements api.StrictServerInterface (deleteBackupDestination).
func (o *operations) DeleteBackupDestination(context.Context, api.DeleteBackupDestinationRequestObject) (api.DeleteBackupDestinationResponseObject, error) {
	return nil, notYet("deleteBackupDestination")
}

// TestBackupDestination implements api.StrictServerInterface (testBackupDestination).
func (o *operations) TestBackupDestination(context.Context, api.TestBackupDestinationRequestObject) (api.TestBackupDestinationResponseObject, error) {
	return nil, notYet("testBackupDestination")
}

// ConnectBackupRepository implements api.StrictServerInterface (connectBackupRepository).
func (o *operations) ConnectBackupRepository(context.Context, api.ConnectBackupRepositoryRequestObject) (api.ConnectBackupRepositoryResponseObject, error) {
	return nil, notYet("connectBackupRepository")
}

// ListBackupPlans implements api.StrictServerInterface (listBackupPlans).
func (o *operations) ListBackupPlans(context.Context, api.ListBackupPlansRequestObject) (api.ListBackupPlansResponseObject, error) {
	return nil, notYet("listBackupPlans")
}

// GetBackupPlan implements api.StrictServerInterface (getBackupPlan).
func (o *operations) GetBackupPlan(context.Context, api.GetBackupPlanRequestObject) (api.GetBackupPlanResponseObject, error) {
	return nil, notYet("getBackupPlan")
}

// PutBackupPlan implements api.StrictServerInterface (putBackupPlan).
func (o *operations) PutBackupPlan(context.Context, api.PutBackupPlanRequestObject) (api.PutBackupPlanResponseObject, error) {
	return nil, notYet("putBackupPlan")
}

// DeleteBackupPlan implements api.StrictServerInterface (deleteBackupPlan).
func (o *operations) DeleteBackupPlan(context.Context, api.DeleteBackupPlanRequestObject) (api.DeleteBackupPlanResponseObject, error) {
	return nil, notYet("deleteBackupPlan")
}

// StartBackup implements api.StrictServerInterface (startBackup).
func (o *operations) StartBackup(context.Context, api.StartBackupRequestObject) (api.StartBackupResponseObject, error) {
	return nil, notYet("startBackup")
}

// ListBackups implements api.StrictServerInterface (listBackups).
func (o *operations) ListBackups(context.Context, api.ListBackupsRequestObject) (api.ListBackupsResponseObject, error) {
	return nil, notYet("listBackups")
}

// GetBackup implements api.StrictServerInterface (getBackup).
func (o *operations) GetBackup(context.Context, api.GetBackupRequestObject) (api.GetBackupResponseObject, error) {
	return nil, notYet("getBackup")
}

// DeleteBackup implements api.StrictServerInterface (deleteBackup).
func (o *operations) DeleteBackup(context.Context, api.DeleteBackupRequestObject) (api.DeleteBackupResponseObject, error) {
	return nil, notYet("deleteBackup")
}

// CancelBackup implements api.StrictServerInterface (cancelBackup).
func (o *operations) CancelBackup(context.Context, api.CancelBackupRequestObject) (api.CancelBackupResponseObject, error) {
	return nil, notYet("cancelBackup")
}

// VerifyBackup implements api.StrictServerInterface (verifyBackup).
func (o *operations) VerifyBackup(context.Context, api.VerifyBackupRequestObject) (api.VerifyBackupResponseObject, error) {
	return nil, notYet("verifyBackup")
}

// BrowseBackup implements api.StrictServerInterface (browseBackup).
func (o *operations) BrowseBackup(context.Context, api.BrowseBackupRequestObject) (api.BrowseBackupResponseObject, error) {
	return nil, notYet("browseBackup")
}

// ListRestores implements api.StrictServerInterface (listRestores).
func (o *operations) ListRestores(context.Context, api.ListRestoresRequestObject) (api.ListRestoresResponseObject, error) {
	return nil, notYet("listRestores")
}

// StartRestore implements api.StrictServerInterface (startRestore).
func (o *operations) StartRestore(context.Context, api.StartRestoreRequestObject) (api.StartRestoreResponseObject, error) {
	return nil, notYet("startRestore")
}

// GetRestore implements api.StrictServerInterface (getRestore).
func (o *operations) GetRestore(context.Context, api.GetRestoreRequestObject) (api.GetRestoreResponseObject, error) {
	return nil, notYet("getRestore")
}

// CancelRestore implements api.StrictServerInterface (cancelRestore).
func (o *operations) CancelRestore(context.Context, api.CancelRestoreRequestObject) (api.CancelRestoreResponseObject, error) {
	return nil, notYet("cancelRestore")
}
