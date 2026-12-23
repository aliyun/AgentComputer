package settings

import (
	"context"
	"errors"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

	"agentcomputer/internal/config"
	"agentcomputer/internal/docker"
)

const (
	computerPreparationTTL    = 10 * time.Minute
	computerPreparationBudget = docker.ComputerImagePullTimeout + time.Minute
	maxImagePullLayers        = 128
)

type ComputerPreparation struct {
	ID           string                 `json:"id"`
	Revision     int64                  `json:"revision"`
	ApplyScope   string                 `json:"apply_scope,omitempty"`
	Confirmation string                 `json:"confirmation"`
	Status       string                 `json:"status"`
	HasComputer  bool                   `json:"has_computer"`
	Error        string                 `json:"error,omitempty"`
	ErrorCode    string                 `json:"error_code,omitempty"`
	Progress     *ComputerImageProgress `json:"progress,omitempty"`
}

type ComputerImageProgress struct {
	CompletedLayers int                     `json:"completed_layers"`
	ObservedLayers  int                     `json:"observed_layers"`
	Layers          []docker.ImagePullLayer `json:"layers,omitempty"`
}

type computerPreparation struct {
	ComputerPreparation
	key, requestHash, planKey, imageID string
	expires                            time.Time
	cancel                             context.CancelFunc
	layers                             map[string]docker.ImagePullLayer
}

func (p *computerPreparation) snapshot() ComputerPreparation {
	out := p.ComputerPreparation
	if len(p.layers) == 0 {
		return out
	}
	progress := ComputerImageProgress{ObservedLayers: len(p.layers), Layers: slices.Collect(maps.Values(p.layers))}
	slices.SortFunc(progress.Layers, func(a, b docker.ImagePullLayer) int { return strings.Compare(a.ID, b.ID) })
	for _, layer := range progress.Layers {
		if layer.Status == "complete" || layer.Status == "cached" {
			progress.CompletedLayers++
		}
	}
	out.Progress = &progress
	return out
}

func (p *computerPreparation) inProgress() bool {
	return p.Status == "checking" || p.Status == "pulling" || p.Status == "verifying"
}

type ComputerImagePreparer interface {
	PrepareComputerImage(context.Context, *config.Config, func(docker.ImagePreparationUpdate)) (imageID string, err error)
}

func preparationPlanKey(plan Plan) string {
	groups := slices.Clone(plan.Groups)
	for i := range groups {
		groups[i].Active = 0
	}
	return digest(groups)
}

func preparationGroup(plan Plan) (Group, bool) {
	for _, group := range plan.Groups {
		if group.Key == "environment" && group.TargetMode == config.ExecModeDocker && slices.Contains(group.Units, "computer_creation") {
			return group, true
		}
	}
	return Group{}, false
}

func (s *Service) PrepareComputer(ctx context.Context, req ApplyRequest) (ComputerPreparation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireReady(); err != nil {
		return ComputerPreparation{}, err
	}
	if !validIdempotencyKey(req.IdempotencyKey) || req.PreparationID != "" || req.ConfirmRebuild {
		return ComputerPreparation{}, problem(422, "invalid_preparation", "Submit a previewed Settings revision for image preparation.")
	}
	if err := s.verifyRevision(req.Revision); err != nil {
		return ComputerPreparation{}, err
	}
	preparer, ok := s.runtime.(ComputerImagePreparer)
	if !ok {
		return ComputerPreparation{}, problem(503, "runtime_unavailable", "The runtime is not ready for image preparation.")
	}
	if err := s.busyError(); err != nil {
		return ComputerPreparation{}, err
	}
	hash := digest(req)
	if existing := s.preparation; existing != nil && time.Now().Before(existing.expires) {
		if existing.key == req.IdempotencyKey {
			if existing.requestHash != hash {
				return ComputerPreparation{}, problem(409, "idempotency_conflict", "This key was already used for a different preparation.")
			}
			return existing.snapshot(), nil
		}
		if existing.Revision == req.Revision && existing.inProgress() {
			return ComputerPreparation{}, problem(409, "preparation_active", "An image preparation is already in progress.")
		}
	}
	plan, err := s.planSaved(req.ApplyScope)
	if err != nil {
		return ComputerPreparation{}, err
	}
	group, needed := preparationGroup(plan)
	if !needed {
		return ComputerPreparation{}, problem(422, "invalid_preparation", "This Settings plan does not require Computer image preparation.")
	}
	if group.ComputerState != ComputerStateOnDemand && !resourceID(group.ComputerID) {
		return ComputerPreparation{}, problem(409, "computer_unverified", "The existing Computer could not be verified. Inspect Docker before preparing the replacement.")
	}
	if err := modePlanError(plan); err != nil {
		return ComputerPreparation{}, err
	}
	if err := s.validateModeTarget(ctx, s.desired, plan, true); err != nil {
		return ComputerPreparation{}, err
	}
	if err := s.validateCandidate(ctx, s.desired, plan); err != nil {
		return ComputerPreparation{}, err
	}
	if req.Confirmation != plan.Confirmation {
		return ComputerPreparation{}, invalidConfirmation()
	}
	id, err := newID()
	if err != nil {
		return ComputerPreparation{}, safeError(err)
	}
	target, err := mergeConfigUnits(s.effective, s.desired, group.Units, s.location)
	if err != nil {
		return ComputerPreparation{}, candidateValidationError(err)
	}
	if s.preparation != nil {
		s.preparation.cancel()
	}
	workerCtx, cancel := context.WithTimeout(context.Background(), computerPreparationBudget)
	p := &computerPreparation{
		ComputerPreparation: ComputerPreparation{ID: id, Revision: req.Revision, ApplyScope: req.ApplyScope, Confirmation: req.Confirmation, Status: "checking", HasComputer: group.ComputerID != ""},
		key:                 req.IdempotencyKey, requestHash: hash, planKey: preparationPlanKey(plan), expires: time.Now().Add(computerPreparationBudget + computerPreparationTTL), cancel: cancel,
	}
	s.preparation = p
	s.worker.Add(1)
	go s.runComputerPreparation(workerCtx, p, preparer, target)
	return p.ComputerPreparation, nil
}

func (s *Service) runComputerPreparation(ctx context.Context, p *computerPreparation, preparer ComputerImagePreparer, target *config.Config) {
	defer s.worker.Done()
	defer p.cancel()
	image, err := preparer.PrepareComputerImage(ctx, target, func(update docker.ImagePreparationUpdate) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.preparation != p || !p.inProgress() {
			return
		}
		switch {
		case update.Phase == "pulling" && p.Status == "checking":
			p.Status = "pulling"
		case update.Phase == "verifying" && p.Status == "pulling":
			p.Status = "verifying"
		case update.Layer.ID != "" && p.Status == "pulling":
			layer := update.Layer
			prior, seen := p.layers[layer.ID]
			if !seen && len(p.layers) >= maxImagePullLayers {
				return
			}
			if seen && prior.Status == layer.Status && layer.Total == 0 {
				if layer.Current < prior.Current {
					layer.Current = prior.Current
				}
				if prior.Total >= layer.Current {
					layer.Total = prior.Total
				}
			}
			if p.layers == nil {
				p.layers = make(map[string]docker.ImagePullLayer)
			}
			p.layers[layer.ID] = layer
		}
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.preparation != p || p.Status == "canceled" {
		return
	}
	p.expires = time.Now().Add(computerPreparationTTL)
	if err != nil || image == "" || ctx.Err() != nil {
		wasPulling := p.Status == "pulling"
		p.Status = "failed"
		p.ErrorCode, p.Error = "inspectFailed", "The official image could not be verified locally. The existing Computer was not changed."
		if wasPulling {
			p.ErrorCode, p.Error = "pullFailed", "The official image could not be downloaded. Check Docker and registry connectivity. The existing Computer was not changed."
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if wasPulling {
				p.ErrorCode, p.Error = "pullTimeout", "Pulling the official image timed out. The existing Computer was not changed."
			} else {
				p.ErrorCode, p.Error = "inspectTimeout", "Checking the official image timed out. The existing Computer was not changed."
			}
		}
		log.Printf("[settings] event=computer_image_prepare_failed preparation=%s revision=%d message=%q", p.ID, p.Revision, p.Error)
		return
	}
	p.Status, p.imageID = "ready", image
}

func (s *Service) ComputerPreparation(id string, cancel bool) (ComputerPreparation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireReady(); err != nil {
		return ComputerPreparation{}, err
	}
	p := s.preparation
	if p == nil || p.ID != id || p.Revision != s.revision || !time.Now().Before(p.expires) {
		return ComputerPreparation{}, problem(404, "preparation_not_found", "This preparation expired. Preview and prepare the target again.")
	}
	if cancel && (p.inProgress() || p.Status == "ready") {
		p.Status = "canceled"
		p.expires = time.Now().Add(computerPreparationTTL)
		p.cancel()
	}
	return p.snapshot(), nil
}

func (s *Service) verifyComputerPreparation(plan Plan, req ApplyRequest) (string, error) {
	if !plan.PrepareComputer {
		if req.PreparationID != "" || req.ConfirmRebuild {
			return "", problem(409, "preparation_changed", "The Settings target changed. Preview the target again.")
		}
		return "", nil
	}
	p := s.preparation
	if p == nil || p.ID != req.PreparationID || p.Status != "ready" || p.Revision != req.Revision || p.ApplyScope != req.ApplyScope || p.Confirmation != req.Confirmation || p.planKey != preparationPlanKey(plan) || !time.Now().Before(p.expires) {
		return "", problem(409, "computer_preparation_required", "Prepare the official image and confirm the current target before applying.")
	}
	if p.HasComputer && !req.ConfirmRebuild {
		return "", problem(422, "computer_rebuild_confirmation_required", "Confirm that the existing Computer may be removed.")
	}
	return p.imageID, nil
}

type imagePreparationKey struct{}

func PreparedComputerImage(ctx context.Context) string {
	id, _ := ctx.Value(imagePreparationKey{}).(string)
	return id
}
