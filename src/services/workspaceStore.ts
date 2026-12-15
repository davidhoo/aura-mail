import {
  AIProviderConfig,
  AIRoutingConfig,
  BehaviorPreferences,
  EmailItem,
  MailAccount,
  MCPAuditLog,
  MCPConfig,
  NavView,
  NoiseGroup,
  PrivacyGuardrails,
} from '../types';
import { isMyGo } from 'mygo-runtime';
import { WorkspaceStore } from '../../mygo';

const STORAGE_KEY = 'aura-mail:workspace:v1';

export interface WorkspaceSnapshot {
  version: 1;
  activeView: NavView;
  activeAccountId: string;
  accounts: MailAccount[];
  emails: EmailItem[];
  noiseGroups: NoiseGroup[];
  providers: AIProviderConfig[];
  routing: AIRoutingConfig;
  privacy: PrivacyGuardrails;
  preferences: BehaviorPreferences;
  mcpConfig: MCPConfig;
  mcpLogs: MCPAuditLog[];
}

export async function loadWorkspaceSnapshot(): Promise<WorkspaceSnapshot | null> {
  let raw: string | null = null;
  if (isMyGo()) {
    raw = await WorkspaceStore.load();
  } else if (typeof window !== 'undefined') {
    raw = window.localStorage.getItem(STORAGE_KEY);
  }

  if (!raw) return null;
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!isWorkspaceSnapshot(parsed)) {
      throw new Error('workspace snapshot has an unsupported shape');
    }
    return parsed;
  } catch (error) {
    if (error instanceof Error) throw error;
    throw new Error('workspace snapshot is invalid');
  }
}

export async function saveWorkspaceSnapshot(snapshot: WorkspaceSnapshot): Promise<void> {
  const raw = JSON.stringify(snapshot);
  if (isMyGo()) {
    await WorkspaceStore.save(raw);
    return;
  }
  if (typeof window !== 'undefined') {
    window.localStorage.setItem(STORAGE_KEY, raw);
  }
}

function isWorkspaceSnapshot(value: unknown): value is WorkspaceSnapshot {
  if (!value || typeof value !== 'object') return false;
  const candidate = value as Partial<WorkspaceSnapshot>;
  return (
    candidate.version === 1 &&
    typeof candidate.activeView === 'string' &&
    typeof candidate.activeAccountId === 'string' &&
    Array.isArray(candidate.accounts) &&
    Array.isArray(candidate.emails) &&
    Array.isArray(candidate.noiseGroups) &&
    Array.isArray(candidate.providers) &&
    !!candidate.routing &&
    !!candidate.privacy &&
    !!candidate.preferences &&
    !!candidate.mcpConfig &&
    Array.isArray(candidate.mcpLogs)
  );
}
