import type { ModelPricingLookup } from '@omnara/react'
import type {
  ConfiguredModelSummary,
  DiscoveredModelPricing,
  ProjectModelGrantEffectiveReasoning,
  ProjectModelGrantListItem,
} from '@omnara/sdk'

export interface ModelChoice extends ConfiguredModelSummary {
  pricing: DiscoveredModelPricing | undefined
  reasoning: ProjectModelGrantEffectiveReasoning
}

export function modelChoice(
  { model, effective_reasoning }: ProjectModelGrantListItem,
  pricing: ModelPricingLookup,
): ModelChoice {
  return {
    ...model,
    pricing: pricing.pricingFor(model.model_provider_config_id, model.provider_model_slug),
    reasoning: effective_reasoning,
  }
}
