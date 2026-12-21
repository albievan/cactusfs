package adminapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/adminapi/api"
	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/share"
	"github.com/albievan/cactusfs/internal/ports"
)

// Sending a file by email (PLAN Goal AT, ADR-0051). Who may send, read or
// revoke what, and what a recipient's token, password and ticket open, are
// the use cases' to decide (EmailShareService, ReceiveService,
// SharingSettingsService), through the single authorizer; these carry the
// contract's shapes to them and back. The three receiving operations are
// public in the contract: no cookie is read for them, they take no
// Idempotency-Key and no CSRF token, and their answers are never cached or
// referred from.

// The receiving operations, as the router matches them.
const (
	patternReceiveInspect  = "POST " + BasePath + "/email-shares/receive"
	patternReceiveClaim    = "POST " + BasePath + "/email-shares/receive/claim"
	patternReceiveDownload = "POST " + BasePath + "/email-shares/receive/download"
)

// patternSendEmailShare is the send of a file by email: its body holds the
// password of the session's user and the security code, and nothing of it
// is kept, as for an unlock.
const patternSendEmailShare = "POST " + BasePath + "/email-shares"

// shareRefusalCodes are the problem codes of the reasons a code of a file
// sent by email cannot be issued (app.ShareCodeRefusal).
var shareRefusalCodes = map[string]string{
	app.RefusedSSEC:       "ShareSseCNotSupported",
	app.RefusedNoEmail:    "NoEmailAddress",
	app.RefusedNoPassword: "NoLocalPassword",
}

// receiving reports whether an operation is one of the recipient's.
func receiving(pattern string) bool {
	switch pattern {
	case patternReceiveInspect, patternReceiveClaim, patternReceiveDownload:
		return true
	}
	return false
}

// emailShares is the use case of sending, or the answer of a node that was
// not given it.
func (o *operations) emailShares() (*app.EmailShareService, error) {
	if o.h.cfg.EmailShares == nil {
		return nil, notYet("email shares")
	}
	return o.h.cfg.EmailShares, nil
}

// receive is the use case of receiving, or the answer of a node that was
// not given it.
func (o *operations) receive() (*app.ReceiveService, error) {
	if o.h.cfg.Receive == nil {
		return nil, notYet("receiving email shares")
	}
	return o.h.cfg.Receive, nil
}

// sharingSettings is the use case of Settings › Sharing, or the answer of a
// node that was not given it.
func (o *operations) sharingSettings() (*app.SharingSettingsService, error) {
	if o.h.cfg.SharingSettings == nil {
		return nil, notYet("sharing settings")
	}
	return o.h.cfg.SharingSettings, nil
}

// emailShareOf is a share as the contract shows it: no hash, package or
// claim.
func emailShareOf(s share.Share) api.EmailShare {
	out := api.EmailShare{
		Id: s.ID, Sender: s.SenderUser, Bucket: s.Object.Bucket, Key: s.Object.Key, VersionId: s.Object.VersionID,
		FileName: s.ArchiveName, ArchiveName: share.ArchiveFileName(s.Object.Key), Size: s.Size,
		DestinationEmail: s.DestinationEmail, Status: api.EmailShareStatus(s.Status),
		CodeRequestedAt: s.CodeRequestedAt, CreatedAt: s.CreatedAt,
	}
	if s.SenderEmail != "" {
		out.SenderEmail = &s.SenderEmail
	}
	if s.ArchiveSize > 0 {
		out.ArchiveSize = &s.ArchiveSize
	}
	if s.VoidReason != "" {
		reason := s.VoidReason
		out.VoidReason = &reason
	}
	if s.OTPFailures > 0 {
		out.OtpFailures = &s.OTPFailures
	}
	for _, t := range []struct {
		at   time.Time
		into **time.Time
	}{{s.SentAt, &out.SentAt}, {s.ExpiresAt, &out.ExpiresAt}, {s.DownloadedAt, &out.DownloadedAt}, {s.EndedAt, &out.EndedAt}} {
		if !t.at.IsZero() {
			at := t.at
			*t.into = &at
		}
	}
	if s.RecipientIP.IsValid() {
		ip := s.RecipientIP.String()
		out.RecipientIp = &ip
	}
	return out
}

// sharingSettingsOf is Settings › Sharing as the contract shows it.
func sharingSettingsOf(s share.Settings) api.SharingSettings {
	return api.SharingSettings{
		Enabled: s.Enabled, LinkTtlMinutes: int(s.LinkTTL / time.Minute), MaxObjectBytes: s.MaxObjectBytes,
		MaxSharesPerDay: s.MaxSharesPerDay, RecordRetentionDays: int(s.RecordRetention / (24 * time.Hour)),
	}
}

// GetEmailSharing implements api.StrictServerInterface.
func (o *operations) GetEmailSharing(ctx context.Context, _ api.GetEmailSharingRequestObject) (api.GetEmailSharingResponseObject, error) {
	svc, err := o.emailShares()
	if err != nil {
		return nil, err
	}
	available, err := svc.Availability(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	out := api.GetEmailSharing200JSONResponse{
		Enabled: available.Enabled, LinkTtlMinutes: int(available.Settings.LinkTTL / time.Minute),
		MaxObjectBytes: available.Settings.MaxObjectBytes, MaxSharesPerDay: available.Settings.MaxSharesPerDay,
	}
	if available.Reason != "" {
		reason := api.EmailSharingAvailabilityReason(available.Reason)
		out.Reason = &reason
	}
	if available.SenderEmailMasked != "" {
		out.SenderEmailMasked = &available.SenderEmailMasked
	}
	return out, nil
}

// RequestEmailShareCode implements api.StrictServerInterface.
func (o *operations) RequestEmailShareCode(ctx context.Context, request api.RequestEmailShareCodeRequestObject) (api.RequestEmailShareCodeResponseObject, error) {
	svc, err := o.emailShares()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	in := app.ShareCodeInput{Bucket: request.Body.Bucket, Key: request.Body.Key}
	if request.Body.VersionId != nil {
		in.VersionID = *request.Body.VersionId
	}
	issued, err := svc.RequestCode(ctx, who(ctx), infoOf(ctx).token, in)
	if err != nil {
		return nil, err
	}
	return api.RequestEmailShareCode202JSONResponse{RequestId: issued.RequestID, ExpiresAt: issued.ExpiresAt, SentTo: issued.SentTo}, nil
}

// SendEmailShare implements api.StrictServerInterface. The password and the
// code are handed to the use case and kept nowhere here.
func (o *operations) SendEmailShare(ctx context.Context, request api.SendEmailShareRequestObject) (api.SendEmailShareResponseObject, error) {
	svc, err := o.emailShares()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	info := infoOf(ctx)
	message := ""
	if request.Body.Message != nil {
		message = *request.Body.Message
	}
	made, err := svc.Send(ctx, who(ctx), info.token, app.SendInput{
		RequestID: request.Body.RequestId, Destination: request.Body.DestinationEmail, Password: request.Body.Password, Code: request.Body.Code,
		Message: message,
	})
	if err != nil {
		if errors.Is(err, domain.ErrCredentialNotFound) && errors.Is(err, domain.ErrTooManyAttempts) {
			// This request ended its session, for too many wrong
			// passwords: the browser forgets its cookie, as after an
			// unlock that ended it.
			info.sessionEnded = true
		}
		return nil, err
	}
	return api.SendEmailShare202JSONResponse(emailShareOf(made)), nil
}

// ListEmailShares implements api.StrictServerInterface.
func (o *operations) ListEmailShares(ctx context.Context, request api.ListEmailSharesRequestObject) (api.ListEmailSharesResponseObject, error) {
	svc, err := o.emailShares()
	if err != nil {
		return nil, err
	}
	params := request.Params
	filter := ports.ShareFilter{}
	if params.Sender != nil {
		filter.Sender = *params.Sender
	}
	if params.Status != nil {
		filter.Status = share.Status(*params.Status)
	}
	if params.Bucket != nil {
		filter.Bucket = *params.Bucket
	}
	if params.From != nil {
		filter.From = *params.From
	}
	if params.To != nil {
		filter.To = *params.To
	}
	if params.After != nil {
		filter.After = *params.After
	}
	if params.Limit != nil {
		filter.Limit = *params.Limit
	}
	shares, next, err := svc.List(ctx, who(ctx), filter)
	if err != nil {
		return nil, err
	}
	out := api.ListEmailShares200JSONResponse{Shares: make([]api.EmailShare, len(shares))}
	for i, s := range shares {
		out.Shares[i] = emailShareOf(s)
	}
	if next != "" {
		out.Next = &next
	}
	return out, nil
}

// GetEmailShare implements api.StrictServerInterface.
func (o *operations) GetEmailShare(ctx context.Context, request api.GetEmailShareRequestObject) (api.GetEmailShareResponseObject, error) {
	svc, err := o.emailShares()
	if err != nil {
		return nil, err
	}
	found, err := svc.Get(ctx, who(ctx), request.Id)
	if err != nil {
		return nil, err
	}
	return api.GetEmailShare200JSONResponse(emailShareOf(found)), nil
}

// RevokeEmailShare implements api.StrictServerInterface.
func (o *operations) RevokeEmailShare(ctx context.Context, request api.RevokeEmailShareRequestObject) (api.RevokeEmailShareResponseObject, error) {
	svc, err := o.emailShares()
	if err != nil {
		return nil, err
	}
	revoked, err := svc.Revoke(ctx, who(ctx), request.Id)
	if err != nil {
		return nil, err
	}
	return api.RevokeEmailShare200JSONResponse(emailShareOf(revoked)), nil
}

// GetSharingSettings implements api.StrictServerInterface.
func (o *operations) GetSharingSettings(ctx context.Context, _ api.GetSharingSettingsRequestObject) (api.GetSharingSettingsResponseObject, error) {
	svc, err := o.sharingSettings()
	if err != nil {
		return nil, err
	}
	current, err := svc.Get(ctx, who(ctx))
	if err != nil {
		return nil, err
	}
	return api.GetSharingSettings200JSONResponse(sharingSettingsOf(current)), nil
}

// PutSharingSettings implements api.StrictServerInterface.
func (o *operations) PutSharingSettings(ctx context.Context, request api.PutSharingSettingsRequestObject) (api.PutSharingSettingsResponseObject, error) {
	svc, err := o.sharingSettings()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	b := request.Body
	kept, err := svc.Put(ctx, who(ctx), share.Settings{
		Enabled: b.Enabled, LinkTTL: time.Duration(b.LinkTtlMinutes) * time.Minute, MaxObjectBytes: b.MaxObjectBytes,
		MaxSharesPerDay: b.MaxSharesPerDay, RecordRetention: time.Duration(b.RecordRetentionDays) * 24 * time.Hour,
	})
	if err != nil {
		return nil, err
	}
	return api.PutSharingSettings200JSONResponse(sharingSettingsOf(kept)), nil
}

// InspectEmailShare implements api.StrictServerInterface.
func (o *operations) InspectEmailShare(ctx context.Context, request api.InspectEmailShareRequestObject) (api.InspectEmailShareResponseObject, error) {
	svc, err := o.receive()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	found, err := svc.Inspect(ctx, request.Body.Token, infoOf(ctx).session)
	if err != nil {
		return nil, err
	}
	downloading := found.Claimed(o.h.cfg.Clock.Now())
	out := api.InspectEmailShare200JSONResponse{
		FileName: found.ArchiveName, ArchiveName: share.ArchiveFileName(found.Object.Key), Size: found.Size, ArchiveSize: found.ArchiveSize,
		Sender: found.SenderUser, ExpiresAt: found.ExpiresAt, Status: api.EmailShareStatus(found.Status), Downloading: &downloading,
	}
	if downloading {
		until := found.Lease.Until
		out.ClaimExpiresAt = &until
	}
	return out, nil
}

// ClaimEmailShare implements api.StrictServerInterface.
func (o *operations) ClaimEmailShare(ctx context.Context, request api.ClaimEmailShareRequestObject) (api.ClaimEmailShareResponseObject, error) {
	svc, err := o.receive()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no body", domain.ErrInvalidArgument)
	}
	ticket, err := svc.Claim(ctx, request.Body.Token, request.Body.Otp, infoOf(ctx).session)
	if err != nil {
		return nil, err
	}
	return api.ClaimEmailShare200JSONResponse{Ticket: ticket.Value, ExpiresAt: ticket.ExpiresAt}, nil
}

// DownloadEmailShare implements api.StrictServerInterface. The package is
// streamed by receiveDownload, which ends the link only once the last byte
// was written without an error.
func (o *operations) DownloadEmailShare(ctx context.Context, request api.DownloadEmailShareRequestObject) (api.DownloadEmailShareResponseObject, error) {
	svc, err := o.receive()
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, fmt.Errorf("%w: no ticket", domain.ErrInvalidArgument)
	}
	d, err := svc.Download(ctx, request.Body.Ticket, infoOf(ctx).session)
	if err != nil {
		return nil, err
	}
	return receiveDownload{ctx: ctx, download: d, info: infoOf(ctx), logger: o.h.cfg.Logger}, nil
}

// receiveDownload streams a package and completes its download when every
// byte was written.
type receiveDownload struct {
	ctx      context.Context
	download *app.Download
	info     *requestInfo
	logger   *slog.Logger
}

// VisitDownloadEmailShareResponse implements
// api.DownloadEmailShareResponseObject. The answer has begun once the
// headers are written: a failure after it cuts the transfer, and the link
// is not ended. Ranges are not served: the whole package or nothing.
func (r receiveDownload) VisitDownloadEmailShareResponse(w http.ResponseWriter) error {
	defer func() { _ = r.download.Close() }()
	header := w.Header()
	header.Set("Content-Type", "application/zip")
	header.Set("Content-Length", strconv.FormatInt(r.download.Size, 10))
	header.Set("Content-Disposition", attachment(r.download.Name))
	r.info.started = true
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, r.download); err != nil {
		r.logger.InfoContext(r.ctx, "a download of a file sent by email was cut", slog.String("request_id", r.info.id),
			slog.String("share", r.download.Share.ID), slog.Any("error", err))
		return nil
	}
	if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	// Every byte is with the client: the one download is recorded, under
	// a context the client leaving now does not cancel.
	if err := r.download.Complete(context.WithoutCancel(r.ctx)); err != nil {
		r.logger.WarnContext(r.ctx, "a download of a file sent by email could not be recorded as complete", slog.String("request_id", r.info.id),
			slog.String("share", r.download.Share.ID), slog.Any("error", err))
	}
	return nil
}
