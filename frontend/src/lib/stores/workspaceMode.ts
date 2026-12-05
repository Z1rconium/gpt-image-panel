import { writable } from 'svelte/store';

export type WorkspaceMode = 'studio' | 'agent';

export type WorkspaceModeState = {
  mode: WorkspaceMode;
  conversationId: string | null;
};

function initialWorkspaceModeState(): WorkspaceModeState {
  if (typeof window === 'undefined') return { mode: 'studio', conversationId: null };
  const params = new URLSearchParams(window.location.search);
  const mode: WorkspaceMode = params.get('mode') === 'agent' ? 'agent' : 'studio';
  return {
    mode,
    conversationId: mode === 'agent' ? params.get('conversation') : null
  };
}

const initialState: WorkspaceModeState = initialWorkspaceModeState();

function createWorkspaceModeStore() {
  const { subscribe, set, update } = writable<WorkspaceModeState>(initialState);

  return {
    subscribe,
    setMode(mode: WorkspaceMode) {
      update((state) => ({ ...state, mode }));
    },
    setConversation(conversationId: string | null) {
      update((state) => ({ ...state, conversationId }));
    },
    apply(state: WorkspaceModeState) {
      set(state);
    }
  };
}

export const workspaceModeStore = createWorkspaceModeStore();
