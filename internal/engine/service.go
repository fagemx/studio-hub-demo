package engine

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/studio-hub/studio-hub/internal/asset"
	"github.com/studio-hub/studio-hub/internal/billing"
	"github.com/studio-hub/studio-hub/internal/catalog"
	"github.com/studio-hub/studio-hub/internal/realtime"
	"github.com/studio-hub/studio-hub/internal/storage"
	"github.com/studio-hub/studio-hub/pkg/workercontract"
)

var (
	ErrOrderNotFound         = errors.New("order not found")
	ErrJobNotFound           = errors.New("job step not found")
	ErrInvalidState          = errors.New("invalid order state transition")
	ErrFreePreviewInProgress = errors.New("workspace already has an active free preview in progress")
	ErrDailyFreeQuotaReached = errors.New("daily free preview quota reached")
	ErrQuoteMismatch         = errors.New("quote hash mismatch; refresh preview before confirming spend")
	ErrQuoteExpired          = errors.New("quote expired; run preview again to refresh quote")
	ErrLeaseMismatch         = errors.New("job is not currently leased by this worker")
	ErrInvalidInput          = errors.New("invalid engine input")
)

const (
	defaultLeaseSeconds       = 90
	maxLeaseSeconds           = 600
	defaultMaxAttempts        = 3
	defaultReconcileHoldDelay = 75 * time.Second
)

type Service struct {
	db                 *gorm.DB
	catalog            *catalog.Service
	billing            *billing.Service
	assets             *asset.Service
	store              storage.ObjectStore
	broker             *realtime.Broker
	noSpend            bool
	retryBackoffBase   time.Duration
	reconcileHoldDelay time.Duration
}

type Deps struct {
	DB                 *gorm.DB
	Catalog            *catalog.Service
	Billing            *billing.Service
	Assets             *asset.Service
	Store              storage.ObjectStore
	Broker             *realtime.Broker
	NoSpend            bool
	RetryBackoffBase   time.Duration // Defaults to 2s (River-style attempt^4 * base with +-10% jitter); set <0 for zero backoff in unit tests.
	ReconcileHoldDelay time.Duration // Defaults to 75s (>60s reconciler GraceAge) when holding jobs with unresolved provider invocations; set <0 for 0 in unit tests.
}

func NewService(d Deps) *Service {
	backoffBase := d.RetryBackoffBase
	if backoffBase == 0 {
		backoffBase = 2 * time.Second
	}
	reconcileHold := d.ReconcileHoldDelay
	if reconcileHold == 0 {
		reconcileHold = defaultReconcileHoldDelay
	}
	return &Service{
		db:                 d.DB,
		catalog:            d.Catalog,
		billing:            d.Billing,
		assets:             d.Assets,
		store:              d.Store,
		broker:             d.Broker,
		noSpend:            d.NoSpend,
		retryBackoffBase:   backoffBase,
		reconcileHoldDelay: reconcileHold,
	}
}

type CreateOrderInput struct {
	WorkspaceID  uuid.UUID
	UserID       uuid.UUID
	LineSlug     string
	TemplateSlug string
	Title        string
	Aspect       string
	Inputs       map[string]any
}

// CreateOrder initializes an order in DRAFT state plus immutable revision #1.
func (s *Service) CreateOrder(ctx context.Context, in CreateOrderInput) (OrderDetail, error) {
	var tmpl *catalog.Template
	lineSlug := strings.TrimSpace(in.LineSlug)
	aspect := strings.TrimSpace(in.Aspect)
	mergedInputs := map[string]any{}

	if slug := strings.TrimSpace(in.TemplateSlug); slug != "" {
		t, err := s.catalog.GetTemplateBySlug(ctx, slug)
		if err != nil {
			return OrderDetail{}, err
		}
		tmpl = &t
		if lineSlug == "" {
			lineSlug = t.LineSlug
		}
		if aspect == "" {
			aspect = t.Aspect
		}
		if len(t.DefaultInputsJSON) > 0 {
			_ = json.Unmarshal(t.DefaultInputsJSON, &mergedInputs)
		}
	}

	line, err := s.catalog.GetLine(ctx, lineSlug)
	if err != nil {
		return OrderDetail{}, err
	}
	if aspect == "" {
		var aspects []string
		_ = json.Unmarshal(line.SupportedAspects, &aspects)
		if len(aspects) > 0 {
			aspect = aspects[0]
		}
	}

	for k, v := range in.Inputs {
		mergedInputs[k] = v
	}
	if err := catalog.ValidateInputs(line, aspect, mergedInputs); err != nil {
		return OrderDetail{}, err
	}

	inputsBytes, err := json.Marshal(mergedInputs)
	if err != nil {
		return OrderDetail{}, fmt.Errorf("marshal inputs: %w", err)
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		if tmpl != nil {
			title = tmpl.Title
		} else {
			title = line.Name
		}
	}

	now := time.Now().UTC()
	orderID := uuid.New()
	revID := uuid.New()
	var tmplID *uuid.UUID
	if tmpl != nil {
		id := tmpl.ID
		tmplID = &id
	}

	ord := Order{
		ID:                orderID,
		WorkspaceID:       in.WorkspaceID,
		CreatedByUserID:   in.UserID,
		LineSlug:          line.Slug,
		TemplateID:        tmplID,
		Title:             title,
		Aspect:            aspect,
		CurrentRevisionID: &revID,
		Status:            OrderStatusDraft,
		LastError:         "",
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	rev := OrderRevision{
		ID:             revID,
		OrderID:        orderID,
		WorkspaceID:    in.WorkspaceID,
		RevNo:          1,
		Kind:           RevisionKindInitial,
		InputsJSON:     inputsBytes,
		PricingVersion: line.PricingVersion,
		QCReportJSON:   json.RawMessage(`{}`),
		CreatedAt:      now,
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&ord).Error; err != nil {
			return err
		}
		if err := tx.Create(&rev).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return OrderDetail{}, err
	}

	return OrderDetail{
		Order:           ord,
		CurrentRevision: rev,
		Revisions:       []OrderRevision{rev},
	}, nil
}

type CreateRevisionInput struct {
	WorkspaceID uuid.UUID
	OrderID     uuid.UUID
	Kind        string
	Inputs      map[string]any
}

// CreateRevision forks a new immutable revision for single-shot reshoot, edit, or retry.
func (s *Service) CreateRevision(ctx context.Context, in CreateRevisionInput) (OrderDetail, error) {
	kind := strings.ToUpper(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = RevisionKindEdit
	}
	if kind != RevisionKindEdit && kind != RevisionKindReshoot {
		return OrderDetail{}, fmt.Errorf("%w: revision kind must be EDIT or RESHOOT", ErrInvalidInput)
	}

	var detail OrderDetail
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ord Order
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND workspace_id = ?", in.OrderID, in.WorkspaceID).
			First(&ord).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrOrderNotFound
			}
			return err
		}

		switch ord.Status {
		case OrderStatusPreviewQueued, OrderStatusPaidQueued, OrderStatusRendering:
			return fmt.Errorf("%w: cannot create revision while order is %s", ErrInvalidState, ord.Status)
		}

		line, err := catalog.GetLineTx(tx, ord.LineSlug)
		if err != nil {
			return err
		}

		var prev OrderRevision
		if err := tx.Where("order_id = ?", ord.ID).Order("rev_no DESC").First(&prev).Error; err != nil {
			return err
		}

		merged := map[string]any{}
		if len(prev.InputsJSON) > 0 {
			_ = json.Unmarshal(prev.InputsJSON, &merged)
		}
		for k, v := range in.Inputs {
			merged[k] = v
		}
		if err := catalog.ValidateInputs(line, ord.Aspect, merged); err != nil {
			return err
		}
		inputsBytes, err := json.Marshal(merged)
		if err != nil {
			return err
		}

		now := time.Now().UTC()
		parentID := prev.ID
		rev := OrderRevision{
			ID:               uuid.New(),
			OrderID:          ord.ID,
			WorkspaceID:      ord.WorkspaceID,
			RevNo:            prev.RevNo + 1,
			ParentRevisionID: &parentID,
			Kind:             kind,
			InputsJSON:       inputsBytes,
			PricingVersion:   line.PricingVersion,
			QCReportJSON:     json.RawMessage(`{}`),
			CreatedAt:        now,
		}
		if err := tx.Create(&rev).Error; err != nil {
			return err
		}

		ord.CurrentRevisionID = &rev.ID
		ord.Status = OrderStatusDraft
		ord.LastError = ""
		ord.UpdatedAt = now
		if err := tx.Save(&ord).Error; err != nil {
			return err
		}

		detail = OrderDetail{Order: ord, CurrentRevision: rev}
		return nil
	})
	return detail, err
}

// GetOrder loads an order, all immutable revisions, recent jobs, and short-lived playback URLs.
func (s *Service) GetOrder(ctx context.Context, workspaceID, orderID uuid.UUID) (OrderDetail, error) {
	var ord Order
	if err := s.db.WithContext(ctx).
		Where("id = ? AND workspace_id = ?", orderID, workspaceID).
		First(&ord).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return OrderDetail{}, ErrOrderNotFound
		}
		return OrderDetail{}, err
	}

	var revs []OrderRevision
	if err := s.db.WithContext(ctx).
		Where("order_id = ?", ord.ID).
		Order("rev_no DESC").
		Find(&revs).Error; err != nil {
		return OrderDetail{}, err
	}
	var current OrderRevision
	for _, r := range revs {
		if ord.CurrentRevisionID != nil && r.ID == *ord.CurrentRevisionID {
			current = r
			break
		}
	}
	if current.ID == uuid.Nil && len(revs) > 0 {
		current = revs[0]
	}

	var jobs []JobStep
	if err := s.db.WithContext(ctx).
		Where("order_id = ?", ord.ID).
		Order("created_at DESC").
		Limit(20).
		Find(&jobs).Error; err != nil {
		return OrderDetail{}, err
	}

	detail := OrderDetail{
		Order:           ord,
		CurrentRevision: current,
		Revisions:       revs,
		Jobs:            jobs,
	}
	if s.store != nil {
		if current.PreviewStorageKey != "" {
			if u, err := s.store.PresignGet(ctx, current.PreviewStorageKey, 30*time.Minute); err == nil {
				detail.PreviewURL = u
			}
		}
		if current.OutputStorageKey != "" {
			if u, err := s.store.PresignGet(ctx, current.OutputStorageKey, 30*time.Minute); err == nil {
				detail.OutputURL = u
			}
		}
	}
	return detail, nil
}

func (s *Service) ListOrders(ctx context.Context, workspaceID uuid.UUID, limit int) ([]Order, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var out []Order
	err := s.db.WithContext(ctx).
		Where("workspace_id = ?", workspaceID).
		Order("created_at DESC").
		Limit(limit).
		Find(&out).Error
	return out, err
}

// RequestPreview enqueues a 0-credit preview_animatic job into the low-priority free_preview pool
// while enforcing per-workspace concurrency (max 1 active) and daily free quota limits.
func (s *Service) RequestPreview(ctx context.Context, workspaceID, orderID uuid.UUID) (JobStep, error) {
	var job JobStep
	var revID uuid.UUID

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ord Order
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND workspace_id = ?", orderID, workspaceID).
			First(&ord).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrOrderNotFound
			}
			return err
		}
		if ord.Status != OrderStatusDraft {
			return fmt.Errorf("%w: preview requires DRAFT status, got %s", ErrInvalidState, ord.Status)
		}
		if ord.CurrentRevisionID == nil {
			return fmt.Errorf("%w: order missing current revision", ErrInvalidState)
		}

		// Lock workspace row via daily quota check to prevent burst bypass.
		var ws struct {
			DailyFreeQuota int
		}
		if err := tx.Raw("SELECT daily_free_quota FROM workspaces WHERE id = ? FOR UPDATE", workspaceID).Scan(&ws).Error; err != nil {
			return err
		}

		var activeFree int64
		if err := tx.Model(&JobStep{}).
			Where("workspace_id = ? AND mode = ? AND status IN ?",
				workspaceID, workercontract.ModePreviewAnimatic, []string{JobStatusQueued, JobStatusRunning}).
			Count(&activeFree).Error; err != nil {
			return err
		}
		if activeFree >= 1 {
			return ErrFreePreviewInProgress
		}

		startOfDay := time.Now().UTC().Truncate(24 * time.Hour)
		var usedToday int64
		if err := tx.Model(&JobStep{}).
			Where("workspace_id = ? AND mode = ? AND created_at >= ?",
				workspaceID, workercontract.ModePreviewAnimatic, startOfDay).
			Count(&usedToday).Error; err != nil {
			return err
		}
		if ws.DailyFreeQuota > 0 && int(usedToday) >= ws.DailyFreeQuota {
			return ErrDailyFreeQuotaReached
		}

		line, err := catalog.GetLineTx(tx, ord.LineSlug)
		if err != nil {
			return err
		}
		var rev OrderRevision
		if err := tx.Where("id = ?", *ord.CurrentRevisionID).First(&rev).Error; err != nil {
			return err
		}
		revID = rev.ID

		now := time.Now().UTC()
		job = JobStep{
			ID:          uuid.New(),
			OrderID:     ord.ID,
			RevisionID:  rev.ID,
			WorkspaceID: workspaceID,
			StepKey:     "preview_animatic",
			Mode:        workercontract.ModePreviewAnimatic,
			WorkerType:  line.WorkerType,
			Priority:    workercontract.PriorityFreePreview,
			NoSpend:     true,
			Status:      JobStatusQueued,
			AvailableAt: now,
			MaxAttempts: 2,
			PayloadJSON: rev.InputsJSON,
			ResultJSON:  json.RawMessage(`{}`),
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := tx.Create(&job).Error; err != nil {
			return err
		}

		ord.Status = OrderStatusPreviewQueued
		ord.LastError = ""
		ord.UpdatedAt = now
		return tx.Save(&ord).Error
	})
	if err != nil {
		return JobStep{}, err
	}

	s.publish(ctx, realtime.Event{
		Type:        "order.preview_queued",
		WorkspaceID: workspaceID,
		OrderID:     orderID,
		RevisionID:  &revID,
		JobID:       &job.ID,
		Status:      OrderStatusPreviewQueued,
		ProgressPct: 0,
		Message:     "free animatic preview queued",
	})
	s.wakeup(ctx, job.WorkerType)
	return job, nil
}

type ApproveSpendInput struct {
	WorkspaceID        uuid.UUID
	OrderID            uuid.UUID
	QuoteHash          string
	IdempotencyKey     string
	ExpectedRevisionID uuid.UUID
	ExpectedCredits    *int64
}

type ApproveSpendResult struct {
	Order       Order                 `json:"order"`
	Revision    OrderRevision         `json:"revision"`
	Reservation billing.ReserveResult `json:"reservation"`
	Job         JobStep               `json:"job"`
}

// ApproveSpend atomically verifies the locked quote, reserves credits via billing.ReserveCreditsTx,
// transitions the order to PAID_QUEUED, and inserts a high-priority render_final job_step
// inside ONE PostgreSQL transaction (zero dual-write gap).
func (s *Service) ApproveSpend(ctx context.Context, in ApproveSpendInput) (ApproveSpendResult, error) {
	quoteHash := strings.TrimSpace(in.QuoteHash)
	idemKey := strings.TrimSpace(in.IdempotencyKey)
	if quoteHash == "" || idemKey == "" {
		return ApproveSpendResult{}, fmt.Errorf("%w: quote_hash and idempotency_key are required", ErrInvalidInput)
	}

	var out ApproveSpendResult
	var queuedRender bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Strict lock order: orders -> wallets -> credit_reservations
		var ord Order
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND workspace_id = ?", in.OrderID, in.WorkspaceID).
			First(&ord).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrOrderNotFound
			}
			return err
		}

		if ord.CurrentRevisionID == nil {
			return fmt.Errorf("%w: missing current revision", ErrInvalidState)
		}
		var rev OrderRevision
		if err := tx.Where("id = ? AND order_id = ? AND workspace_id = ?", *ord.CurrentRevisionID, ord.ID, in.WorkspaceID).First(&rev).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return billing.ErrOrderOrRevisionNotFound
			}
			return err
		}
		// Compatibility callers pin both fields from the submitted reservation.
		// Recheck inside the order lock, including before an idempotent replay.
		if in.ExpectedRevisionID != uuid.Nil && in.ExpectedRevisionID != rev.ID {
			return billing.ErrOrderOrRevisionNotFound
		}
		if in.ExpectedCredits != nil {
			if *in.ExpectedCredits <= 0 {
				return billing.ErrInvalidAmount
			}
			if *in.ExpectedCredits != rev.QuoteCredits {
				return ErrQuoteMismatch
			}
		}

		// A matching key can only replay the quote that was approved.
		if rev.QuoteHash == "" || rev.QuoteHash != quoteHash {
			return ErrQuoteMismatch
		}

		// Idempotent replay if the same reservation key already approved this revision.
		if ord.Status != OrderStatusPreviewReady {
			if rev.ReservationID != nil {
				var existingRes billing.CreditReservation
				err := tx.Where("id = ? AND reserve_idempotency_key = ? AND workspace_id = ? AND order_id = ? AND revision_id = ?", *rev.ReservationID, idemKey, in.WorkspaceID, ord.ID, rev.ID).First(&existingRes).Error
				if err == nil {
					var existingJob JobStep
					if err := tx.Where("order_id = ? AND revision_id = ? AND workspace_id = ? AND mode = ?", ord.ID, rev.ID, in.WorkspaceID, workercontract.ModeRenderFinal).
						Order("created_at DESC").First(&existingJob).Error; err != nil {
						if errors.Is(err, gorm.ErrRecordNotFound) {
							return fmt.Errorf("%w: approved revision is missing its render job", ErrInvalidState)
						}
						return err
					}
					w, err := billing.GetWalletTx(tx, in.WorkspaceID)
					if err != nil {
						return err
					}
					out = ApproveSpendResult{
						Order:    ord,
						Revision: rev,
						Reservation: billing.ReserveResult{
							Wallet:      w,
							Reservation: existingRes,
							Replayed:    true,
						},
						Job: existingJob,
					}
					return nil
				}
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
			}
			return fmt.Errorf("%w: approve-spend requires PREVIEW_READY status, got %s", ErrInvalidState, ord.Status)
		}

		// Expiry gates new spending. A retry can still retrieve a prior approval.
		now := time.Now().UTC()
		if rev.QuoteExpiresAt == nil || now.After(*rev.QuoteExpiresAt) {
			return ErrQuoteExpired
		}

		line, err := catalog.GetLineTx(tx, ord.LineSlug)
		if err != nil {
			return err
		}

		res, err := s.billing.ReserveCreditsTx(tx, billing.ReserveInput{
			WorkspaceID:    in.WorkspaceID,
			OrderID:        ord.ID,
			RevisionID:     rev.ID,
			Credits:        rev.QuoteCredits,
			IdempotencyKey: idemKey,
			Note:           fmt.Sprintf("approve order %s rev %d", ord.ID.String(), rev.RevNo),
		})
		if err != nil {
			return err
		}

		resID := res.Reservation.ID
		rev.ReservationID = &resID
		if err := tx.Save(&rev).Error; err != nil {
			return err
		}

		job := JobStep{
			ID:          uuid.New(),
			OrderID:     ord.ID,
			RevisionID:  rev.ID,
			WorkspaceID: in.WorkspaceID,
			StepKey:     "render_final",
			Mode:        workercontract.ModeRenderFinal,
			WorkerType:  line.WorkerType,
			Priority:    workercontract.PriorityPaidCritical,
			NoSpend:     s.noSpend,
			Status:      JobStatusQueued,
			AvailableAt: now,
			MaxAttempts: defaultMaxAttempts,
			PayloadJSON: rev.InputsJSON,
			ResultJSON:  json.RawMessage(`{}`),
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := tx.Create(&job).Error; err != nil {
			return err
		}

		ord.Status = OrderStatusPaidQueued
		ord.LastError = ""
		ord.UpdatedAt = now
		if err := tx.Save(&ord).Error; err != nil {
			return err
		}

		out = ApproveSpendResult{
			Order:       ord,
			Revision:    rev,
			Reservation: res,
			Job:         job,
		}
		queuedRender = true
		return nil
	})
	if err != nil {
		return ApproveSpendResult{}, err
	}
	// Only a newly queued render needs a notification and a worker. The
	// reservation can be reused even when this is the first render job.
	if !queuedRender {
		return out, nil
	}

	s.publish(ctx, realtime.Event{
		Type:        "order.paid_queued",
		WorkspaceID: in.WorkspaceID,
		OrderID:     in.OrderID,
		RevisionID:  &out.Revision.ID,
		JobID:       &out.Job.ID,
		Status:      OrderStatusPaidQueued,
		ProgressPct: 0,
		Message:     fmt.Sprintf("reserved %d credits and queued paid render", out.Revision.QuoteCredits),
	})
	s.wakeup(ctx, out.Job.WorkerType)
	return out, nil
}

// ClaimJob atomically leases the highest-priority queued job matching worker's supported_types
// using PostgreSQL FOR UPDATE SKIP LOCKED. Returns (nil, nil) when no job is waiting.
func (s *Service) ClaimJob(ctx context.Context, req workercontract.ClaimRequest) (*workercontract.JobEnvelope, error) {
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" || len(req.SupportedTypes) == 0 {
		return nil, fmt.Errorf("%w: worker_id and supported_types are required", ErrInvalidInput)
	}
	leaseSec := req.LeaseSeconds
	if leaseSec <= 0 {
		leaseSec = defaultLeaseSeconds
	}
	if leaseSec > maxLeaseSeconds {
		leaseSec = maxLeaseSeconds
	}

	var (
		claimed *JobStep
		ord     Order
		rev     OrderRevision
	)

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var job JobStep
		// Lock order: job_steps -> orders
		res := tx.Raw(`
			SELECT * FROM job_steps
			WHERE status = 'QUEUED' AND available_at <= NOW() AND worker_type IN ?
			ORDER BY priority DESC, available_at ASC, created_at ASC
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		`, req.SupportedTypes).Scan(&job)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 || job.ID == uuid.Nil {
			return nil
		}

		now := time.Now().UTC()
		exp := now.Add(time.Duration(leaseSec) * time.Second)
		job.Status = JobStatusRunning
		job.LeasedBy = workerID
		job.LeaseToken = uuid.NewString()
		base := outputPrefix(job) + job.ID.String() + "/" + job.LeaseToken
		job.ExpectedMediaKey = base + "/video.mp4"
		job.ExpectedManifestKey = base + "/manifest.json"
		job.LeaseExpiresAt = &exp
		job.Attempts++
		job.UpdatedAt = now
		if err := tx.Save(&job).Error; err != nil {
			return err
		}

		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", job.OrderID).First(&ord).Error; err != nil {
			return err
		}
		if err := tx.Where("id = ?", job.RevisionID).First(&rev).Error; err != nil {
			return err
		}

		if job.Mode == workercontract.ModeRenderFinal && ord.Status == OrderStatusPaidQueued {
			ord.Status = OrderStatusRendering
			ord.UpdatedAt = now
			if err := tx.Save(&ord).Error; err != nil {
				return err
			}
		}

		claimed = &job
		return nil
	})
	if err != nil || claimed == nil {
		return nil, err
	}

	baseKey := strings.TrimSuffix(claimed.ExpectedMediaKey, "/video.mp4")
	targets := workercontract.OutputTargets{
		VideoStorageKey:    claimed.ExpectedMediaKey,
		ManifestStorageKey: claimed.ExpectedManifestKey,
		ReportStorageKey:   baseKey + "/qc_report.json",
	}
	if s.store != nil {
		if u, err := s.store.PresignPut(ctx, targets.VideoStorageKey, 30*time.Minute); err == nil {
			targets.VideoPutURL = u
		}
		if u, err := s.store.PresignPut(ctx, targets.ManifestStorageKey, 30*time.Minute); err == nil {
			targets.ManifestPutURL = u
		}
		if u, err := s.store.PresignPut(ctx, targets.ReportStorageKey, 30*time.Minute); err == nil {
			targets.ReportPutURL = u
		}
	}

	var assetURLs map[string]string
	if s.assets != nil {
		ids := extractAssetIDs(claimed.PayloadJSON)
		if len(ids) > 0 {
			assetURLs, _ = s.assets.ResolvePresignedURLsInternal(ctx, claimed.WorkspaceID, ids)
		}
	}

	s.publish(ctx, realtime.Event{
		Type:        "job.claimed",
		WorkspaceID: claimed.WorkspaceID,
		OrderID:     claimed.OrderID,
		RevisionID:  &claimed.RevisionID,
		JobID:       &claimed.ID,
		Status:      ord.Status,
		ProgressPct: 5,
		Message:     fmt.Sprintf("claimed by %s (attempt %d/%d)", workerID, claimed.Attempts, claimed.MaxAttempts),
	})

	return &workercontract.JobEnvelope{
		LeaseToken:     claimed.LeaseToken,
		JobID:          claimed.ID,
		OrderID:        claimed.OrderID,
		RevisionID:     claimed.RevisionID,
		WorkspaceID:    claimed.WorkspaceID,
		StepKey:        claimed.StepKey,
		LineSlug:       ord.LineSlug,
		WorkerType:     claimed.WorkerType,
		Mode:           claimed.Mode,
		Priority:       claimed.Priority,
		NoSpend:        claimed.NoSpend,
		Aspect:         ord.Aspect,
		Attempt:        claimed.Attempts,
		MaxAttempts:    claimed.MaxAttempts,
		LeaseExpiresAt: *claimed.LeaseExpiresAt,
		Inputs:         claimed.PayloadJSON,
		AssetURLs:      assetURLs,
		OutputTargets:  targets,
	}, nil
}

// HeartbeatJob extends the active lease and streams worker progress over SSE.
func (s *Service) HeartbeatJob(ctx context.Context, jobID uuid.UUID, req workercontract.HeartbeatRequest) (JobStep, error) {
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" {
		return JobStep{}, fmt.Errorf("%w: worker_id is required", ErrInvalidInput)
	}
	extend := req.ExtendSeconds
	if extend <= 0 {
		extend = defaultLeaseSeconds
	}
	if extend > maxLeaseSeconds {
		extend = maxLeaseSeconds
	}

	var job JobStep
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", jobID).First(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrJobNotFound
			}
			return err
		}
		if !validLease(job, workerID, req.LeaseToken) {
			return ErrLeaseMismatch
		}
		now := time.Now().UTC()
		exp := now.Add(time.Duration(extend) * time.Second)
		pct := req.ProgressPct
		if pct < 0 {
			pct = 0
		}
		if pct > 99 {
			pct = 99
		}
		job.LeaseExpiresAt = &exp
		job.ProgressPct = pct
		job.ProgressMessage = strings.TrimSpace(req.ProgressMessage)
		job.UpdatedAt = now
		return tx.Save(&job).Error
	})
	if err != nil {
		return JobStep{}, err
	}

	s.publish(ctx, realtime.Event{
		Type:        "job.progress",
		WorkspaceID: job.WorkspaceID,
		OrderID:     job.OrderID,
		RevisionID:  &job.RevisionID,
		JobID:       &job.ID,
		Status:      job.Status,
		ProgressPct: job.ProgressPct,
		Message:     job.ProgressMessage,
	})
	return job, nil
}

// CompleteJob finalizes a leased job step, locks 24h quote for preview jobs, or settles credits
// (refunding surplus) for paid render jobs in ONE atomic transaction.
func (s *Service) CompleteJob(ctx context.Context, jobID uuid.UUID, req workercontract.CompleteRequest) (OrderDetail, error) {
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" {
		return OrderDetail{}, fmt.Errorf("%w: worker_id is required", ErrInvalidInput)
	}

	var (
		detail OrderDetail
		evType string
	)

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Strict lock order: job_steps -> orders -> wallets -> credit_reservations
		var job JobStep
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", jobID).First(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrJobNotFound
			}
			return err
		}
		if !validLease(job, workerID, req.LeaseToken) {
			return ErrLeaseMismatch
		}

		var ord Order
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", job.OrderID).First(&ord).Error; err != nil {
			return err
		}
		var rev OrderRevision
		if err := tx.Where("id = ?", job.RevisionID).First(&rev).Error; err != nil {
			return err
		}

		now := time.Now().UTC()
		if err := s.validateOutputs(ctx, job, req.VideoStorageKey, req.ManifestStorageKey); err != nil {
			return err
		}
		resultBytes, _ := json.Marshal(req)
		job.Status = JobStatusSucceeded
		job.ProgressPct = 100
		job.ProgressMessage = "completed"
		job.ResultJSON = resultBytes
		job.CompletedAt = &now
		job.UpdatedAt = now
		if err := tx.Save(&job).Error; err != nil {
			return err
		}

		if len(req.QCReport) > 0 {
			rev.QCReportJSON = req.QCReport
		}
		if req.ManifestStorageKey != "" {
			rev.ManifestStorageKey = req.ManifestStorageKey
		}

		if job.Mode == workercontract.ModePreviewAnimatic {
			line, err := catalog.GetLineTx(tx, ord.LineSlug)
			if err != nil {
				return err
			}
			inputsMap := map[string]any{}
			_ = json.Unmarshal(rev.InputsJSON, &inputsMap)
			quote, err := catalog.ComputeQuote(line, ord.Aspect, inputsMap, now)
			if err != nil {
				return err
			}
			rev.PreviewStorageKey = req.VideoStorageKey
			rev.PricingVersion = quote.PricingVersion
			rev.QuoteCredits = quote.Credits
			rev.QuoteHash = quote.QuoteHash
			exp := quote.ExpiresAt
			rev.QuoteExpiresAt = &exp
			if err := tx.Save(&rev).Error; err != nil {
				return err
			}

			ord.Status = OrderStatusPreviewReady
			ord.LastError = ""
			ord.UpdatedAt = now
			if err := tx.Save(&ord).Error; err != nil {
				return err
			}
			evType = "order.preview_ready"
		} else {
			if rev.ReservationID == nil {
				return fmt.Errorf("%w: paid render missing reservation_id", ErrInvalidState)
			}
			actualCredits := req.ActualCredits
			if actualCredits <= 0 {
				actualCredits = rev.QuoteCredits
			}
			if _, err := s.billing.SettleCreditsTx(tx, billing.SettleInput{
				WorkspaceID:           ord.WorkspaceID,
				ReservationID:         *rev.ReservationID,
				ActualCredits:         actualCredits,
				ProviderCostUSDMicros: req.ProviderCostUSDMicros,
				IdempotencyKey:        "settle:" + job.ID.String(),
				Note:                  fmt.Sprintf("completed %s via %s", ord.LineSlug, req.ProviderName),
			}); err != nil {
				return err
			}

			rev.OutputStorageKey = req.VideoStorageKey
			if err := tx.Save(&rev).Error; err != nil {
				return err
			}
			ord.Status = OrderStatusCompleted
			ord.LastError = ""
			ord.UpdatedAt = now
			if err := tx.Save(&ord).Error; err != nil {
				return err
			}
			evType = "order.completed"
		}

		detail = OrderDetail{Order: ord, CurrentRevision: rev, Jobs: []JobStep{job}}
		return nil
	})
	if err != nil {
		return OrderDetail{}, err
	}

	s.publish(ctx, realtime.Event{
		Type:        evType,
		WorkspaceID: detail.Order.WorkspaceID,
		OrderID:     detail.Order.ID,
		RevisionID:  &detail.CurrentRevision.ID,
		JobID:       &jobID,
		Status:      detail.Order.Status,
		ProgressPct: 100,
		Message:     evType,
	})
	return detail, nil
}

func outputPrefix(job JobStep) string {
	return fmt.Sprintf("workspaces/%s/orders/%s/revisions/%s/%s/", job.WorkspaceID, job.OrderID, job.RevisionID, job.Mode)
}

func validLease(job JobStep, workerID, token string) bool {
	return job.Status == JobStatusRunning && job.LeasedBy == workerID && token != "" && job.LeaseToken == token && job.LeaseExpiresAt != nil && job.LeaseExpiresAt.After(time.Now())
}

func (s *Service) validateOutputs(ctx context.Context, job JobStep, mediaKey, manifestKey string) error {
	if mediaKey != job.ExpectedMediaKey || job.ExpectedMediaKey == "" || manifestKey != job.ExpectedManifestKey || job.ExpectedManifestKey == "" {
		return fmt.Errorf("%w: output does not match this lease", ErrInvalidInput)
	}
	for i, key := range []string{mediaKey, manifestKey} {
		if i == 1 && key == "" {
			continue
		}
		if err := storage.ValidateOutputKey(key, outputPrefix(job)); err != nil {
			return fmt.Errorf("%w: invalid output storage key", ErrInvalidInput)
		}
		if s.store != nil {
			exists, err := s.store.Exists(ctx, key)
			if err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("%w: output object is missing", ErrInvalidInput)
			}
		}
	}
	return nil
}

// FailJob handles worker-reported failures: re-queues retryable jobs up to MaxAttempts,
// or permanently fails and automatically refunds frozen credits on paid render jobs.
func (s *Service) FailJob(ctx context.Context, jobID uuid.UUID, req workercontract.FailRequest) (JobStep, error) {
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" {
		return JobStep{}, fmt.Errorf("%w: worker_id is required", ErrInvalidInput)
	}

	var (
		outJob   JobStep
		ordState string
	)

	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var job JobStep
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", jobID).First(&job).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrJobNotFound
			}
			return err
		}
		if !validLease(job, workerID, req.LeaseToken) {
			return ErrLeaseMismatch
		}

		var err error
		outJob, ordState, err = s.failLockedJobTx(tx, job, req.Retryable, strings.TrimSpace(req.ErrorCode+": "+req.Message))
		return err
	})
	if err != nil {
		return JobStep{}, err
	}

	s.publish(ctx, realtime.Event{
		Type:        "job.failed",
		WorkspaceID: outJob.WorkspaceID,
		OrderID:     outJob.OrderID,
		RevisionID:  &outJob.RevisionID,
		JobID:       &outJob.ID,
		Status:      ordState,
		ProgressPct: outJob.ProgressPct,
		Message:     outJob.LastError,
	})
	return outJob, nil
}

type ReapReport struct {
	Requeued int
	Refunded int
	Failed   int
}

// ReapExpiredLeases finds RUNNING jobs whose worker lease expired (crashed/disconnected worker),
// re-queues those with remaining attempts, and permanently fails + refunds exhausted paid jobs.
func (s *Service) ReapExpiredLeases(ctx context.Context, batchSize int, workerTypes ...string) (ReapReport, error) {
	if batchSize <= 0 {
		batchSize = 20
	}
	var report ReapReport

	for i := 0; i < batchSize; i++ {
		var (
			reaped   bool
			requeued bool
			refunded bool
			ev       *realtime.Event
		)

		err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var job JobStep
			query := `
				SELECT * FROM job_steps
				WHERE status = 'RUNNING' AND lease_expires_at IS NOT NULL AND lease_expires_at < NOW()
			`
			var args []any
			if len(workerTypes) > 0 {
				query += " AND worker_type IN ? "
				args = append(args, workerTypes)
			}
			query += `
				ORDER BY lease_expires_at ASC
				FOR UPDATE SKIP LOCKED
				LIMIT 1
			`
			res := tx.Raw(query, args...).Scan(&job)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 || job.ID == uuid.Nil {
				return nil
			}
			reaped = true

			updated, ordState, err := s.failLockedJobTx(tx, job, true, "lease_expired: worker stopped sending heartbeats")
			if err != nil {
				return err
			}
			if updated.Status == JobStatusQueued {
				requeued = true
			} else if ordState == OrderStatusFailedRefunded {
				refunded = true
			}
			ev = &realtime.Event{
				Type:        "job.reaped",
				WorkspaceID: updated.WorkspaceID,
				OrderID:     updated.OrderID,
				RevisionID:  &updated.RevisionID,
				JobID:       &updated.ID,
				Status:      ordState,
				Message:     updated.LastError,
			}
			return nil
		})
		if err != nil {
			return report, err
		}
		if !reaped {
			break
		}
		if requeued {
			report.Requeued++
		} else {
			report.Failed++
			if refunded {
				report.Refunded++
			}
		}
		if ev != nil {
			s.publish(ctx, *ev)
		}
	}

	return report, nil
}

func (s *Service) failLockedJobTx(tx *gorm.DB, job JobStep, retryable bool, errMsg string) (JobStep, string, error) {
	// Check unresolved provider invocations BEFORE locking orders (strict lock order:
	// job_steps -> provider_invocations -> orders). Never terminally fail or refund
	// an order while an upstream provider invocation is RESERVING/IN_FLIGHT/SUCCEEDED:
	// wait for ReconcileStuckInvocations to definitively resolve FOUND vs NOT_FOUND.
	var unresolvedInvocations int64
	if err := tx.Table("provider_invocations").
		Where("job_step_id = ? AND status IN ?", job.ID, []string{"RESERVING", "IN_FLIGHT", "SUCCEEDED"}).
		Count(&unresolvedInvocations).Error; err != nil {
		return JobStep{}, "", err
	}

	var ord Order
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", job.OrderID).First(&ord).Error; err != nil {
		return JobStep{}, "", err
	}

	now := time.Now().UTC()
	if errMsg == "" || errMsg == ":" {
		errMsg = "unknown worker error"
	}

	if unresolvedInvocations > 0 {
		job.Status = JobStatusQueued
		job.LeasedBy = ""
		job.LeaseExpiresAt = nil
		job.LeaseToken = ""
		if job.MaxAttempts > 0 && job.Attempts >= job.MaxAttempts {
			job.Attempts = job.MaxAttempts - 1
		}
		holdDelay := s.reconcileHoldDelay
		if holdDelay < 0 {
			holdDelay = 0
		}
		holdUntil := now.Add(holdDelay)
		nextRetry := s.nextRetryAt(now, job.Attempts)
		if nextRetry.After(holdUntil) {
			job.AvailableAt = nextRetry
		} else {
			job.AvailableAt = holdUntil
		}
		job.LastError = errMsg
		job.UpdatedAt = now
		if err := tx.Save(&job).Error; err != nil {
			return JobStep{}, "", err
		}
		if job.Mode == workercontract.ModeRenderFinal {
			ord.Status = OrderStatusPaidQueued
		} else {
			ord.Status = OrderStatusPreviewQueued
		}
		ord.LastError = errMsg
		ord.UpdatedAt = now
		if err := tx.Save(&ord).Error; err != nil {
			return JobStep{}, "", err
		}
		return job, ord.Status, nil
	}

	if retryable && job.Attempts < job.MaxAttempts {
		job.Status = JobStatusQueued
		job.LeasedBy = ""
		job.LeaseExpiresAt = nil
		job.LeaseToken = ""
		job.AvailableAt = s.nextRetryAt(now, job.Attempts)
		job.LastError = errMsg
		job.UpdatedAt = now
		if err := tx.Save(&job).Error; err != nil {
			return JobStep{}, "", err
		}
		if job.Mode == workercontract.ModeRenderFinal {
			ord.Status = OrderStatusPaidQueued
		} else {
			ord.Status = OrderStatusPreviewQueued
		}
		ord.LastError = errMsg
		ord.UpdatedAt = now
		if err := tx.Save(&ord).Error; err != nil {
			return JobStep{}, "", err
		}
		return job, ord.Status, nil
	}

	// Terminal failure
	job.Status = JobStatusFailed
	job.LeasedBy = ""
	job.LeaseExpiresAt = nil
	job.LastError = errMsg
	job.CompletedAt = &now
	job.UpdatedAt = now
	if err := tx.Save(&job).Error; err != nil {
		return JobStep{}, "", err
	}

	if job.Mode == workercontract.ModeRenderFinal {
		var rev OrderRevision
		if err := tx.Where("id = ?", job.RevisionID).First(&rev).Error; err != nil {
			return JobStep{}, "", err
		}
		if rev.ReservationID != nil {
			if _, err := s.billing.RefundCreditsTx(tx, billing.RefundInput{
				WorkspaceID:    ord.WorkspaceID,
				ReservationID:  *rev.ReservationID,
				IdempotencyKey: "refund:" + job.ID.String(),
				Note:           "auto refund on terminal job failure: " + errMsg,
			}); err != nil {
				return JobStep{}, "", err
			}
		}
		ord.Status = OrderStatusFailedRefunded
	} else {
		ord.Status = OrderStatusDraft
	}
	ord.LastError = errMsg
	ord.UpdatedAt = now
	if err := tx.Save(&ord).Error; err != nil {
		return JobStep{}, "", err
	}
	return job, ord.Status, nil
}

// PruneCompletedJobs removes terminal job_steps older than olderThan in bounded batches
// (River-style job cleaner) to keep queue indexes compact over months of operation.
func (s *Service) PruneCompletedJobs(ctx context.Context, olderThan time.Duration, batchLimit int) (int64, error) {
	if olderThan <= 0 {
		olderThan = 7 * 24 * time.Hour
	}
	if batchLimit <= 0 {
		batchLimit = 500
	}
	cutoff := time.Now().UTC().Add(-olderThan)
	res := s.db.WithContext(ctx).Exec(`
		DELETE FROM job_steps
		WHERE id IN (
			SELECT id FROM job_steps
			WHERE status IN ('SUCCEEDED', 'FAILED') AND completed_at IS NOT NULL AND completed_at < ?
			ORDER BY completed_at ASC
			LIMIT ?
		)
	`, cutoff, batchLimit)
	return res.RowsAffected, res.Error
}

func (s *Service) nextRetryAt(now time.Time, attempts int) time.Time {
	if s.retryBackoffBase < 0 {
		return now
	}
	if attempts < 1 {
		attempts = 1
	}
	// River-inspired polynomial backoff: base * attempt^4 (2s, 32s, 162s...) capped at 15m, +-10% jitter.
	delaySec := s.retryBackoffBase.Seconds() * math.Pow(float64(attempts), 4)
	const maxSec = 15 * 60.0
	if delaySec > maxSec {
		delaySec = maxSec
	}
	jitter := (cryptoFloat64()*0.2 - 0.1) * delaySec
	finalDur := time.Duration((delaySec + jitter) * float64(time.Second))
	if finalDur < 0 {
		finalDur = 0
	}
	return now.Add(finalDur)
}

func cryptoFloat64() float64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0.5
	}
	return float64(binary.BigEndian.Uint64(b[:])>>11) / (1 << 53)
}

func (s *Service) publish(ctx context.Context, ev realtime.Event) {
	if s.broker != nil {
		s.broker.Publish(ctx, ev)
	}
}

func (s *Service) wakeup(ctx context.Context, workerType string) {
	if s.broker != nil {
		s.broker.PublishJobWakeup(ctx, workerType)
	}
}

func extractAssetIDs(raw json.RawMessage) []uuid.UUID {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	rawList, ok := m["asset_ids"].([]any)
	if !ok {
		return nil
	}
	var ids []uuid.UUID
	for _, item := range rawList {
		if str, ok := item.(string); ok {
			if id, err := uuid.Parse(str); err == nil {
				ids = append(ids, id)
			}
		}
	}
	return ids
}
