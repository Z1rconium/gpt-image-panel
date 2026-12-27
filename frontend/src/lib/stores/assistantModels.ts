import { createAssistantModelsController } from '$lib/features/assistant/models';

/**
 * The Agent composer's model dropdown reads the saved AI Assistant connection.
 *
 * A single app-wide instance keeps one list for the whole session; saving the
 * settings invalidates it because a stored key can change while both the old
 * and the new value still render as a mask.
 */
export const agentAssistantModels = createAssistantModelsController();

export function invalidateAgentAssistantModels() {
  agentAssistantModels.invalidate();
}
