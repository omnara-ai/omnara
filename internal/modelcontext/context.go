package modelcontext

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

// VerifiedSnapshot keeps the runtime contract and the event watermark tied to
// the same configuration. Only VerifySnapshot can populate it.
type VerifiedSnapshot struct {
	snapshot executionstore.AgentConfigSnapshotRecord
	contract *agentconfig.RuntimeContract
}

func VerifySnapshot(snapshot executionstore.AgentConfigSnapshotRecord) (*VerifiedSnapshot, error) {
	contract, err := agentconfig.RuntimeContractFromCompiled(
		snapshot.AgentConfig.CompiledDefinition,
		snapshot.AgentConfig.EffectiveDefinitionHash,
	)
	if err != nil {
		return nil, err
	}
	return &VerifiedSnapshot{snapshot: snapshot, contract: &contract}, nil
}

func (v *VerifiedSnapshot) Contract() agentconfig.RuntimeContract {
	return *v.contract
}

type Builder struct {
	Store      Store
	Skills     SkillStore
	Normalizer Normalizer
}

func (b Builder) Build(ctx context.Context, input BuildInput) (Bundle, error) {
	if b.Store == nil {
		return Bundle{}, fmt.Errorf("modelcontext store is required")
	}
	if input.Now.IsZero() {
		return Bundle{}, fmt.Errorf("modelcontext build time is required")
	}
	verified := input.AgentConfigSnapshot
	if verified == nil {
		captured, err := b.Store.CaptureAgentConfigForModelContext(ctx, input.ProjectID, input.AgentID)
		if err != nil {
			return Bundle{}, err
		}
		verified, err = VerifySnapshot(captured)
		if err != nil {
			return Bundle{}, err
		}
	}
	if verified.contract == nil {
		return Bundle{}, fmt.Errorf("modelcontext requires a verified snapshot")
	}
	snapshot := verified.snapshot
	contract := verified.Contract()
	skipHistory := snapshot.NoCheckpointsOrToolResults(input.AgentID)
	watermark := snapshot.InputEventSequence
	afterSequence := int64(0)
	var checkpointRef *CheckpointRef
	if input.CheckpointOverride != nil {
		if strings.TrimSpace(input.CheckpointOverride.Summary) == "" ||
			input.CheckpointOverride.SummarizedThroughEventSequence <= 0 ||
			input.CheckpointOverride.SummarizedThroughEventSequence > watermark {
			return Bundle{}, fmt.Errorf("valid checkpoint override within the model context watermark is required")
		}
		checkpointCopy := *input.CheckpointOverride
		if checkpointCopy.ID == "" {
			checkpointCopy.ID = "candidate"
		}
		checkpointRef = &checkpointCopy
		afterSequence = checkpointCopy.SummarizedThroughEventSequence
	} else if !skipHistory {
		checkpoint, hasCheckpoint, err := b.Store.GetLatestApplicableContextCheckpoint(
			ctx,
			input.ProjectID,
			input.AgentID,
			watermark,
		)
		if err != nil {
			return Bundle{}, err
		}
		if hasCheckpoint {
			afterSequence = checkpoint.SummarizedThroughEventSequence
			checkpointRef = &CheckpointRef{
				ID:                             checkpoint.ID.String(),
				Sequence:                       checkpoint.CheckpointEventSequence,
				SummarizedThroughEventSequence: checkpoint.SummarizedThroughEventSequence,
				Summary:                        checkpoint.Summary,
			}
		}
	}
	if checkpointRef != nil {
		endsWithOutputLimit, err := b.Store.IsOutputLimitBoundary(
			ctx, input.ProjectID, input.AgentID, checkpointRef.SummarizedThroughEventSequence,
		)
		if err != nil {
			return Bundle{}, fmt.Errorf("load checkpoint output boundary: %w", err)
		}
		checkpointRef.EndsWithOutputLimit = endsWithOutputLimit
	}
	messages, toolCalls, err := loadContextWindow(ctx, b.Store, TranscriptWindowInput{
		ProjectID: input.ProjectID, AgentID: input.AgentID, Watermark: watermark, AfterSequence: afterSequence,
	}, skipHistory)
	if err != nil {
		return Bundle{}, err
	}
	toolSpecs, err := RuntimeContractToolSpecs(
		ctx,
		b.Store,
		input.ProjectID,
		input.AgentID,
		contract,
		input.Now,
	)
	if err != nil {
		return Bundle{}, err
	}
	var catalogSkills []skillstore.SkillRecord
	if hasBuiltInTool(toolSpecs, toolcatalog.ToolNameSkill) {
		if b.Skills == nil {
			return Bundle{}, fmt.Errorf("modelcontext skill store is required")
		}
		catalogSkills, err = loadSkillCatalog(ctx, b.Skills, input.ProjectID, contract)
		if err != nil {
			return Bundle{}, err
		}
	}
	bundle := Bundle{
		ProjectID:          input.ProjectID,
		AgentID:            input.AgentID,
		TurnID:             input.TurnID,
		OpeningInputIDs:    input.OpeningInputIDs,
		InputEventSequence: watermark,
		AgentConfigID:      snapshot.AgentConfig.ID,
		SystemPrompt:       defaultSystemPromptForContract(contract, toolSpecs, catalogSkills),
	}
	bundle.ContextCheckpoint = checkpointRef
	if len(toolSpecs) > 0 {
		bundle.ToolSpecs = toolSpecs
	}
	bundle.Messages = messages
	for _, toolCall := range toolCalls {
		parts := toolCall.ResultContentParts
		if len(parts) == 0 {
			parts = json.RawMessage(`[]`)
		}
		parts, err = modelToolResultContentParts(toolCall.Outcome, parts)
		if err != nil {
			return Bundle{}, fmt.Errorf("project tool result %s: %w", toolCall.ID, err)
		}
		bundle.ToolResults = append(bundle.ToolResults, ToolResultRef{
			ToolCallID:          toolCall.ID.String(),
			DurableID:           toolCall.ToolCallResultID.String(),
			EventID:             toolCall.ToolResultEventID.String(),
			SourceEventSequence: toolCall.SourceEventSequence,
			ResultEventSequence: toolCall.ToolResultEventSequence,
			ModelCallContextID:  toolCall.ModelCallContextID.String(),
			ProviderCallID:      toolCall.ProviderCallID,
			Name:                toolCall.Name,
			Type:                toolCall.Type,
			Input:               toolCall.Input,
			Outcome:             toolCall.Outcome,
			ContentParts:        parts,
		})
	}
	if err := b.resolveMedia(ctx, &bundle, input.MediaProjector, input.TextAttachmentBudgetTokens); err != nil {
		return Bundle{}, err
	}
	if input.MediaProjector != nil {
		bundle.RenderedMedia = input.MediaProjector.ProjectRenderedMedia(bundle)
	}
	if err := normalizerOrDefault(b.Normalizer).Normalize(bundle); err != nil {
		return Bundle{}, err
	}
	return bundle, nil
}

func HasTool(specs []ToolSpec, name string) bool {
	_, ok := ToolSpecByName(specs, name)
	return ok
}

func hasBuiltInTool(specs []ToolSpec, name string) bool {
	spec, ok := ToolSpecByName(specs, name)
	return ok && spec.Type == toolcatalog.ToolTypeBuiltIn
}

func defaultSystemPromptForContract(
	contract agentconfig.RuntimeContract,
	toolSpecs []ToolSpec,
	skills []skillstore.SkillRecord,
) string {
	parts := []string{DefaultSystemPrompt()}
	if guidance := capabilityGuidance(toolSpecs, contract); guidance != "" {
		parts = append(parts, guidance)
	}
	if instruction := strings.TrimSpace(contract.Instruction); instruction != "" {
		parts = append(parts, instruction)
	}
	if catalog := skillCatalogBlock(skills); catalog != "" {
		parts = append(parts, catalog)
	}
	if len(contract.IntegrationTools) > 0 {
		parts = append(
			parts,
			"Use the integration tools to communicate with external participants. Ordinary assistant text stays in Omnara.",
		)
	}
	return strings.Join(parts, "\n\n")
}

// loadSkillCatalog resolves the contract's attached skill ids to their latest
// revisions at model-call time; name and description are revision content, so
// they are intentionally not baked into the compiled contract. Skills deleted
// since compile are skipped rather than failing the build.
func loadSkillCatalog(
	ctx context.Context,
	store SkillStore,
	projectID uuid.UUID,
	contract agentconfig.RuntimeContract,
) ([]skillstore.SkillRecord, error) {
	if len(contract.Skills) == 0 {
		return nil, nil
	}
	records := make([]skillstore.SkillRecord, 0, len(contract.Skills))
	if batch, ok := store.(skillBatchStore); ok {
		ids := make([]uuid.UUID, 0, len(contract.Skills))
		for _, skill := range contract.Skills {
			ids = append(ids, skill.ID)
		}
		found, err := batch.ListSkillsForDispatch(ctx, projectID, ids)
		if err != nil {
			return nil, fmt.Errorf("resolve skills for catalog: %w", err)
		}
		byID := make(map[uuid.UUID]skillstore.SkillRecord, len(found))
		for _, record := range found {
			byID[record.ID] = record
		}
		for _, skill := range contract.Skills {
			if record, ok := byID[skill.ID]; ok {
				records = append(records, record)
			}
		}
		return records, nil
	}
	for _, skill := range contract.Skills {
		record, err := store.GetSkillForDispatch(ctx, projectID, skill.ID)
		if storeerr.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("resolve skill %s for catalog: %w", skill.ID, err)
		}
		records = append(records, record)
	}
	return records, nil
}

func skillCatalogBlock(skills []skillstore.SkillRecord) string {
	if len(skills) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Skills are specialized instructions you can load on demand. ")
	b.WriteString("Call the `skill` tool with a skill's name to load its instructions. ")
	b.WriteString("When machines are attached, the skill's supporting files are installed ")
	b.WriteString("in its skill directory on each machine ")
	b.WriteString("at $OMNARA_HOME/installations/*/machines/*/skills/{skill_public_id}/")
	b.WriteString("revisions/{skill_revision_public_id}/. ")
	b.WriteString("Resolve any relative paths in a SKILL.md against that directory.\n\n")
	b.WriteString("<available_skills>\n")
	for _, skill := range skills {
		b.WriteString("  <skill>\n")
		b.WriteString("    <name>")
		b.WriteString(skill.Name)
		b.WriteString("</name>\n    <description>")
		b.WriteString(skill.Description)
		b.WriteString("</description>\n  </skill>\n")
	}
	b.WriteString("</available_skills>")
	return b.String()
}
