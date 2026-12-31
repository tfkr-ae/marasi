package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/localstore"
)

const noExtensionSettingsToken = "none"

func extensionDocumentOwner(id uuid.UUID) domain.DocumentOwner {
	return domain.DocumentOwner{Type: domain.DocumentOwnerExtension, ID: id.String()}
}

// formatExtensionSettingsToken returns the opaque precondition token for the
// current saved settings document of a rig, or "none" when nothing is saved.
func formatExtensionSettingsToken(doc *domain.DocumentMetadata) string {
	if doc == nil {
		return noExtensionSettingsToken
	}
	return fmt.Sprintf("%s.%d", doc.ID, doc.Revision)
}

// readExtensionSettings returns installation id's settings document and its
// values, or nil for both when nothing is saved. A project from elsewhere can
// hold several, and the newest is the one that counts: a review shows it, the
// extension reads it, and keepCurrentSettings keeps it. Values that are not a JSON
// object, which only a project edited outside Marasi can hold, read as none.
func readExtensionSettings(ctx context.Context, repo domain.DocumentRepository, id uuid.UUID) (*domain.DocumentMetadata, map[string]any, error) {
	page, err := repo.ListDocumentsContext(ctx, extensionDocumentOwner(id), domain.DocumentListQuery{
		Kind:        domain.ExtensionSettingsDocumentKind,
		Limit:       1,
		IncludeBody: true,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("reading settings of extension %s: %w", id, err)
	}
	if len(page.Items) == 0 {
		return nil, nil, nil
	}
	values, _ := domain.ParseExtensionSettingValues(page.Items[0].Body)
	return &page.Items[0].DocumentMetadata, values, nil
}

// keepCurrentSettings deletes every settings document of installation id except
// the one readExtensionSettings returns, so that no write can make another one
// current. The caller holds project.packageMu.
func (lifecycle *ProjectLifecycle) keepCurrentSettings(ctx context.Context, project *openProject, id uuid.UUID) error {
	deleted, err := project.resources.Repository.KeepNewestDocument(ctx, extensionDocumentOwner(id), domain.ExtensionSettingsDocumentKind)
	if err != nil {
		return fmt.Errorf("keeping one settings document of extension %s: %w", id, err)
	}
	if len(deleted) == 0 {
		return nil
	}
	if lifecycle.publishEvent != nil {
		for _, meta := range deleted {
			lifecycle.publishEvent("document.deleted", newDocumentDeletedEvent(meta))
		}
	}
	return lifecycle.refreshProjectExtensionDataFingerprint(ctx, project, id)
}

// isSettingsDocument reports whether id holds an extension's settings. A
// document that does not exist does not; the write that follows reports it.
func isSettingsDocument(ctx context.Context, repo domain.DocumentRepository, owner domain.DocumentOwner, id uuid.UUID) (bool, error) {
	doc, err := repo.GetDocumentContext(ctx, owner, id)
	if errors.Is(err, domain.ErrDocumentNotFound) {
		return false, nil
	}
	return doc.Kind == domain.ExtensionSettingsDocumentKind, err
}

// settingsLimits returns limits without the extension's storage quota, so an
// extension that filled it cannot stop the researcher from changing a setting.
func settingsLimits(limits domain.DocumentLimits) domain.DocumentLimits {
	limits.ExtensionQuotaBytes = math.MaxInt64
	limits.ExtensionMaxCount = math.MaxInt64
	return limits
}

// changeExtensionSettings leaves owner at most its current settings document,
// runs change with the settings its installed package declares, then makes the running extension read the result. Package
// changes and approvals wait until it returns. The caller holds project
// admission.
func (lifecycle *ProjectLifecycle) changeExtensionSettings(ctx context.Context, owner domain.DocumentOwner, change func(repo domain.DocumentRepository, declared domain.ExtensionSettings) error) error {
	id, err := uuid.Parse(owner.ID)
	if err != nil || owner.Type != domain.DocumentOwnerExtension {
		return fmt.Errorf("%w: only a rig has them", domain.ErrInvalidExtensionSettings)
	}
	if lifecycle == nil {
		return domain.ErrDocumentNotFound
	}
	project := lifecycle.openProject()
	if project == nil {
		return domain.ErrDocumentNotFound
	}
	project.packageMu.Lock()
	defer project.packageMu.Unlock()

	var declared domain.ExtensionSettings
	if st, ok := lifecycle.extensionState(id); ok && st.Manifest != nil {
		declared = st.Manifest.Settings
	}
	repo := project.resources.Repository
	if err := lifecycle.keepCurrentSettings(ctx, project, id); err != nil {
		return err
	}
	if err := change(repo, declared); err != nil {
		return err
	}
	runtime := findExtensionRuntime(lifecycle.proxy, id)
	if runtime == nil {
		return nil
	}
	_, saved, err := readExtensionSettings(ctx, repo, id)
	if err != nil {
		return err
	}
	runtime.SetSavedSettings(saved)
	return nil
}

func checkSettingsBody(declared domain.ExtensionSettings, body json.RawMessage) error {
	values, err := domain.ParseExtensionSettingValues(body)
	if err != nil {
		return err
	}
	return declared.Check(values)
}

func (lifecycle *ProjectLifecycle) createExtensionSettings(ctx context.Context, owner domain.DocumentOwner, input domain.DocumentCreate) (doc domain.Document, err error) {
	err = lifecycle.changeExtensionSettings(ctx, owner, func(repo domain.DocumentRepository, declared domain.ExtensionSettings) error {
		if err := checkSettingsBody(declared, input.Body); err != nil {
			return err
		}
		input.Limits = settingsLimits(input.Limits)
		input.OnlyOfKind = true
		var err error
		doc, err = repo.CreateDocument(owner, input)
		if errors.Is(err, domain.ErrDocumentKindExists) {
			return domain.ErrExtensionSettingsExist
		}
		return err
	})
	return doc, err
}

func (lifecycle *ProjectLifecycle) updateExtensionSettings(ctx context.Context, owner domain.DocumentOwner, docID uuid.UUID, input domain.DocumentUpdate) (doc domain.Document, err error) {
	err = lifecycle.changeExtensionSettings(ctx, owner, func(repo domain.DocumentRepository, declared domain.ExtensionSettings) error {
		if err := checkSettingsBody(declared, input.Body); err != nil {
			return err
		}
		input.Limits = settingsLimits(input.Limits)
		var err error
		doc, err = repo.UpdateDocument(owner, docID, input)
		return err
	})
	return doc, err
}

func (lifecycle *ProjectLifecycle) renameExtensionSettings(ctx context.Context, owner domain.DocumentOwner, docID uuid.UUID, input domain.DocumentRename) (meta domain.DocumentMetadata, err error) {
	err = lifecycle.changeExtensionSettings(ctx, owner, func(repo domain.DocumentRepository, _ domain.ExtensionSettings) error {
		var err error
		meta, err = repo.RenameDocument(owner, docID, input)
		return err
	})
	return meta, err
}

// deleteExtensionSettings deletes the settings document, which resets every
// setting to its default.
func (lifecycle *ProjectLifecycle) deleteExtensionSettings(ctx context.Context, owner domain.DocumentOwner, docID uuid.UUID) (meta domain.DocumentMetadata, err error) {
	err = lifecycle.changeExtensionSettings(ctx, owner, func(repo domain.DocumentRepository, _ domain.ExtensionSettings) error {
		var err error
		meta, err = repo.DeleteDocument(owner, docID)
		return err
	})
	return meta, err
}

// saveApprovedSettings checks values against declared, leaves installation id
// at most its current settings document, and saves values over the usable ones
// in it. The caller holds project.packageMu, and records the approval and loads
// the extension afterwards.
func (lifecycle *ProjectLifecycle) saveApprovedSettings(ctx context.Context, project *openProject, id uuid.UUID, declared domain.ExtensionSettings, values map[string]any) error {
	if err := declared.Check(values); err != nil {
		return err
	}
	if err := lifecycle.keepCurrentSettings(ctx, project, id); err != nil {
		return err
	}
	if len(values) == 0 {
		return nil
	}
	repo := project.resources.Repository
	existing, saved, err := readExtensionSettings(ctx, repo, id)
	if err != nil {
		return err
	}
	merged := declared.Usable(saved)
	maps.Copy(merged, values)
	body, err := json.Marshal(merged)
	if err != nil {
		return fmt.Errorf("encoding settings of extension %s: %w", id, err)
	}

	limits := settingsLimits(lifecycle.proxy.DocumentLimits())
	event := "document.created"
	var doc domain.Document
	if existing == nil {
		doc, err = repo.CreateDocument(extensionDocumentOwner(id), domain.DocumentCreate{
			Kind:       domain.ExtensionSettingsDocumentKind,
			Name:       domain.ExtensionSettingsDocumentName,
			Body:       body,
			OnlyOfKind: true,
			Limits:     limits,
		})
	} else {
		event = "document.updated"
		doc, err = repo.UpdateDocument(extensionDocumentOwner(id), existing.ID, domain.DocumentUpdate{Body: body, ExpectedRevision: &existing.Revision, Limits: limits})
	}
	if err != nil {
		return fmt.Errorf("saving settings of extension %s: %w", id, err)
	}
	if lifecycle.publishEvent != nil {
		lifecycle.publishEvent(event, doc.DocumentMetadata)
	}
	return nil
}

// seedExtensionSettingsFromLibrary copies any usable global library setting
// overrides for pkg.Manifest.ID once into installation id's settings Document
// in repo. Only keys that exist and validate against pkg.Manifest.Settings are
// copied; when none apply, no Document is created.
func (lifecycle *ProjectLifecycle) seedExtensionSettingsFromLibrary(
	ctx context.Context,
	repo marasi.RepositoryProvider,
	store *localstore.Store,
	id uuid.UUID,
	pkg *domain.ExtensionPackage,
) (*domain.DocumentMetadata, map[string]any, error) {
	if store == nil || pkg == nil || len(pkg.Manifest.Settings) == 0 {
		return nil, nil, nil
	}
	overrides, err := store.GetLibrarySettingOverrides(ctx, pkg.Manifest.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("reading library settings for %s: %w", pkg.Manifest.ID, err)
	}
	usable := pkg.Manifest.Settings.Usable(overrides)
	if len(usable) == 0 {
		return nil, nil, nil
	}
	body, err := json.Marshal(usable)
	if err != nil {
		return nil, nil, fmt.Errorf("encoding seeded settings for %s: %w", pkg.Manifest.ID, err)
	}
	limits := domain.DefaultDocumentLimits()
	if lifecycle != nil && lifecycle.proxy != nil {
		limits = lifecycle.proxy.DocumentLimits()
	}
	doc, err := repo.CreateDocument(extensionDocumentOwner(id), domain.DocumentCreate{
		Kind:       domain.ExtensionSettingsDocumentKind,
		Name:       domain.ExtensionSettingsDocumentName,
		Body:       body,
		OnlyOfKind: true,
		Limits:     settingsLimits(limits),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("seeding settings document for %s: %w", pkg.Manifest.ID, err)
	}
	meta := doc.DocumentMetadata
	return &meta, usable, nil
}
