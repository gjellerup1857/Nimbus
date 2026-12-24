import type { AIModelOption } from '../types';

export type AIModelInfo = AIModelOption;

export const OPENROUTER_FREE_ROUTER_ID = 'openrouter/free';
export const OPENROUTER_PRIVACY_SETTINGS_URL = 'https://openrouter.ai/settings/privacy';

const MAX_HISTORY_IMAGES_PER_TURN = 4;

const NON_TEXT_SUBSTRINGS = [
  'stable-diffusion',
  'dall-e',
  'text-embedding',
  'text-moderation',
  'gpt-image',
  'gpt-audio',
  'audio-preview',
] as const;

const NON_TEXT_ID_TOKENS = new Set<string>([
  'lyria',
  'imagen',
  'veo',
  'whisper',
  'tts',
  'dalle',
  'midjourney',
  'flux',
  'sora',
  'kling',
  'suno',
  'udio',
  'music',
  'musicgen',
  'audiogen',
  'embedding',
  'embeddings',
  'embed',
  'rerank',
  'reranker',
  'moderation',
  'transcribe',
  'transcription',
  'speech',
  'sdxl',
  'realtime',
]);

const NON_CHAT_TOKENS = new Set<string>([
  'toolcall',
  'guard',
  'safeguard',
  'shieldgemma',
]);

const TEXT_GEN_PARAMETERS = new Set<string>([
  'max_tokens',
  'max_completion_tokens',
  'temperature',
  'top_p',
  'stop',
  'frequency_penalty',
  'presence_penalty',
]);

const TOOL_ONLY_PARAMETERS = new Set<string>([
  'tools',
  'tool_choice',
  'parallel_tool_calls',
]);

function splitModelTokens(raw: string): string[] {
  return raw
    .trim()
    .toLowerCase()
    .split(/[\/\-_.: \[\]()]+/)
    .filter(Boolean);
}

/**
 * 判定是否為 OpenRouter 免費路由器 (`openrouter/free`)、`:free` 免費模型或定價標示免費之模型。
 */
export function isOpenRouterFreeModel(
  model?: Pick<AIModelInfo, 'id' | 'pricing'> | string | null
): boolean {
  if (!model) return false;
  if (typeof model === 'string') {
    const lower = model.trim().toLowerCase();
    return lower === OPENROUTER_FREE_ROUTER_ID || lower.endsWith(':free');
  }
  if (model.pricing?.isFree) return true;
  const lower = (model.id || '').trim().toLowerCase();
  return lower === OPENROUTER_FREE_ROUTER_ID || lower.endsWith(':free');
}

/**
 * 與後端 `isNonTextGenerationModel` + `isUnsupportedOpenRouterChatModel` 嚴格同構：
 * 攔截實驗別名 (`~` 前綴)、工具專用／安全審核模型，以及生圖／音訊／音樂／生影片／嵌入／重排／即時語音等非一般文字對話模型。
 */
export function isUnsupportedChatModel(
  model?:
    | (Pick<AIModelInfo, 'id' | 'name'> &
        Partial<Pick<AIModelInfo, 'modality' | 'outputModalities' | 'supportedParameters'>>)
    | string
    | null
): boolean {
  if (!model) return false;

  const isObj = typeof model !== 'string';
  const rawId = isObj ? model.id || '' : model;
  const rawName = isObj ? model.name || '' : '';
  const outputModalities = isObj ? model.outputModalities : undefined;
  const modality = isObj ? model.modality || '' : '';
  const supportedParameters = isObj ? model.supportedParameters : undefined;

  if (Array.isArray(outputModalities) && outputModalities.length > 0) {
    const hasText = outputModalities.some((m) => (m || '').trim().toLowerCase() === 'text');
    if (!hasText) return true;
  }

  const arrowIdx = modality.indexOf('->');
  if (arrowIdx >= 0) {
    const outPart = modality.slice(arrowIdx + 2).trim().toLowerCase();
    if (outPart && !outPart.includes('text')) {
      return true;
    }
  }

  const trimmedId = rawId.trim();
  if (trimmedId.startsWith('~')) {
    return true;
  }

  const lowerId = trimmedId.toLowerCase();
  if (lowerId) {
    for (const sub of NON_TEXT_SUBSTRINGS) {
      if (lowerId.includes(sub)) {
        return true;
      }
    }
    for (const tok of splitModelTokens(trimmedId)) {
      if (NON_TEXT_ID_TOKENS.has(tok) || NON_CHAT_TOKENS.has(tok)) {
        return true;
      }
    }
  }

  if (rawName.trim()) {
    for (const tok of splitModelTokens(rawName)) {
      if (NON_CHAT_TOKENS.has(tok)) {
        return true;
      }
    }
  }

  if (Array.isArray(supportedParameters) && supportedParameters.length > 0) {
    let hasTextGenParam = false;
    let hasToolParam = false;
    let hasOtherParam = false;
    for (const rawParam of supportedParameters) {
      const param = (rawParam || '').trim().toLowerCase();
      if (!param) continue;
      if (TEXT_GEN_PARAMETERS.has(param)) {
        hasTextGenParam = true;
      } else if (TOOL_ONLY_PARAMETERS.has(param)) {
        hasToolParam = true;
      } else {
        hasOtherParam = true;
      }
    }
    if (!hasTextGenParam && hasToolParam && !hasOtherParam) {
      return true;
    }
  }

  return false;
}

/**
 * 過濾非一般文字對話模型；`freeOnly` 時僅保留免費模型；
 * 若清單內存在 `openrouter/free` 則將其置頂，其餘嚴格保留原本穩定相對順序。
 */
export function filterAndSortSelectableAIModels(
  models: readonly AIModelInfo[],
  options?: { provider?: string; freeOnly?: boolean }
): AIModelInfo[] {
  if (!Array.isArray(models) || models.length === 0) return [];

  const freeRouterItems: AIModelInfo[] = [];
  const restItems: AIModelInfo[] = [];

  for (const m of models) {
    if (!m || !m.id || isUnsupportedChatModel(m)) continue;
    if (options?.freeOnly && !isOpenRouterFreeModel(m)) continue;
    if (m.id.trim().toLowerCase() === OPENROUTER_FREE_ROUTER_ID) {
      freeRouterItems.push(m);
    } else {
      restItems.push(m);
    }
  }

  return [...freeRouterItems, ...restItems];
}

/**
 * 格式化模型上下文長度（例如 `1048576` -> `1M`、`262144` -> `262K`、`200000` -> `200K`）。
 */
export function formatModelContextLength(ctx?: number): string {
  if (typeof ctx !== 'number' || !Number.isFinite(ctx) || ctx <= 0) return '';
  if (ctx >= 1_000_000) {
    if (ctx % 1_048_576 === 0) {
      return `${ctx / 1_048_576}M`;
    }
    const millions = Math.round((ctx / 1_000_000) * 10) / 10;
    return `${Number.isInteger(millions) ? millions.toFixed(0) : millions}M`;
  }
  if (ctx >= 1_000) {
    return `${Math.round(ctx / 1_000)}K`;
  }
  return String(Math.round(ctx));
}

export interface CleanChatHistoryTurn {
  role: 'user' | 'assistant';
  content: string;
  images?: string[];
}

function extractImageDataUrls(images?: any[]): string[] {
  if (!Array.isArray(images) || images.length === 0) return [];
  const urls: string[] = [];
  for (const item of images) {
    if (typeof item === 'string' && item.trim()) {
      urls.push(item.trim());
    } else if (item && typeof item === 'object' && typeof item.dataUrl === 'string' && item.dataUrl.trim()) {
      urls.push(item.dataUrl.trim());
    }
  }
  return urls.slice(-MAX_HISTORY_IMAGES_PER_TURN);
}

/**
 * 建構乾淨的多輪歷史對話 payload：
 * 1. 排除歡迎訊息與所有 `isError === true` 的 AI 錯誤氣泡；
 * 2. 同時排除緊接於 `isError` AI 氣泡之前的那則失敗 `user` 提問（杜絕切換模型重試殘留連續 `[user, user]` 模板 400）；
 * 3. 轉換為 `{ role: 'user' | 'assistant', content, images? }` 並合併任何殘留相鄰同角色訊息（保留圖片上限）；
 * 4. 最後截取最後 `maxTurns` 則。
 */
export function buildCleanChatHistory<
  T extends {
    id?: string;
    role: 'user' | 'ai';
    text?: string;
    content?: string;
    images?: any[];
    isError?: boolean;
    isWelcome?: boolean;
  },
>(messages: readonly T[], maxTurns = 8): CleanChatHistoryTurn[] {
  if (!Array.isArray(messages) || messages.length === 0 || maxTurns <= 0) {
    return [];
  }

  const cleanedTurns: CleanChatHistoryTurn[] = [];

  for (const m of messages) {
    if (!m) continue;
    const isWelcome = Boolean(
      m.isWelcome || m.id === 'welcome' || (typeof m.id === 'string' && m.id.startsWith('welcome-'))
    );
    if (isWelcome) continue;

    if (m.role === 'ai' && m.isError) {
      if (cleanedTurns.length > 0 && cleanedTurns[cleanedTurns.length - 1].role === 'user') {
        cleanedTurns.pop();
      }
      continue;
    }

    const rawText =
      typeof m.content === 'string' ? m.content : typeof m.text === 'string' ? m.text : '';
    const imageUrls = extractImageDataUrls(m.images);
    if (!rawText.trim() && imageUrls.length === 0) {
      continue;
    }

    cleanedTurns.push({
      role: m.role === 'ai' ? 'assistant' : 'user',
      content: rawText,
      images: imageUrls.length > 0 ? imageUrls : undefined,
    });
  }

  const mergedTurns: CleanChatHistoryTurn[] = [];
  for (const turn of cleanedTurns) {
    const prev = mergedTurns[mergedTurns.length - 1];
    if (prev && prev.role === turn.role) {
      const mergedContent = [prev.content.trim(), turn.content.trim()].filter(Boolean).join('\n\n');
      const combinedImages = [...(prev.images || []), ...(turn.images || [])].slice(
        -MAX_HISTORY_IMAGES_PER_TURN
      );
      prev.content = mergedContent;
      prev.images = combinedImages.length > 0 ? combinedImages : undefined;
    } else {
      mergedTurns.push({
        role: turn.role,
        content: turn.content,
        images: turn.images && turn.images.length > 0 ? [...turn.images] : undefined,
      });
    }
  }

  return mergedTurns.slice(-maxTurns);
}

export type AIErrorKind =
  | 'data_policy'
  | 'rate_limit'
  | 'context_too_long'
  | 'tool_only_model'
  | 'auth'
  | 'billing'
  | 'provider_error'
  | 'generic';

export interface AIErrorGuidance {
  kind: AIErrorKind;
  hint?: string;
  privacyUrl?: string;
  canSwitchFreeRouter: boolean;
  canRetry: boolean;
}

/**
 * 依據原始錯誤訊息與當前供應商／模型分類錯誤原因，提供可行動的繁體中文指引與快捷操作權限。
 */
export function classifyAIErrorGuidance(
  rawMessage: string,
  options?: { provider?: string; model?: string }
): AIErrorGuidance {
  const msg = (rawMessage || '').trim();
  const lower = msg.toLowerCase();
  const provider = (options?.provider || '').trim().toLowerCase();
  const model = (options?.model || '').trim();
  const isOpenRouter = provider
    ? provider === 'openrouter'
    : lower.includes('openrouter') || isOpenRouterFreeModel(model);
  const isAlreadyFreeRouter = model.toLowerCase() === OPENROUTER_FREE_ROUTER_ID;
  const allowSwitchFreeRouter = isOpenRouter && !isAlreadyFreeRouter;

  // 1. OpenRouter 隱私政策封鎖免費模型（Data Policy 404）
  if (
    lower.includes('data policy') ||
    lower.includes('free model publication') ||
    lower.includes('zero data retention') ||
    lower.includes('openrouter.ai/settings/privacy') ||
    msg.includes('隱私設定')
  ) {
    return {
      kind: 'data_policy',
      hint: '您的 OpenRouter 帳號隱私設定目前封鎖免費模型。請先前往 OpenRouter 隱私設定開啟「Free model publication」，完成後即可直接重試。',
      privacyUrl: OPENROUTER_PRIVACY_SETTINGS_URL,
      canSwitchFreeRouter: false,
      canRetry: true,
    };
  }

  // 2. 驗證與權限錯誤（401 / 403 / 無效金鑰）
  if (
    /\bhttp\s*401\b|\bhttp\s*403\b|invalid\s+(?:api\s+|openrouter\s+)?key|unauthorized|user\s+not\s+found|authentication\s+failed|incorrect\s+api\s+key|permission\s+denied/i.test(
      msg
    ) ||
    msg.includes('金鑰無效') ||
    msg.includes('未授權')
  ) {
    return {
      kind: 'auth',
      hint: 'API 金鑰無效、已過期或缺乏呼叫權限，請點擊下方按鈕檢查 AI / OpenRouter 設定。',
      canSwitchFreeRouter: false,
      canRetry: true,
    };
  }

  // 3. 餘額或帳務不足（402 / Insufficient credits）
  if (
    /\bhttp\s*402\b|insufficient\s+credits?|payment\s+required|out\s+of\s+credits?|billing\s+hard\s+limit|more\s+credits|can\s+only\s+afford/i.test(
      msg
    ) ||
    msg.includes('餘額不足') ||
    msg.includes('額度不足')
  ) {
    return {
      kind: 'billing',
      hint: allowSwitchFreeRouter
        ? '目前帳號餘額不足或付費模型額度已用盡，可前往儲值或改用免費自動路由繼續對話。'
        : '目前帳號餘額不足或額度已用盡，請前往供應商後台確認帳務與額度。',
      canSwitchFreeRouter: allowSwitchFreeRouter,
      canRetry: true,
    };
  }

  // 4. 工具專用／非文字對話模型誤選
  if (
    lower.includes('toolcall') ||
    lower.includes('tool_choice') ||
    (lower.includes('tools') &&
      (lower.includes('require') ||
        lower.includes('must') ||
        lower.includes('missing') ||
        lower.includes('empty'))) ||
    isUnsupportedChatModel(model) ||
    msg.includes('僅支援工具呼叫') ||
    msg.includes('不支援聊天輸出')
  ) {
    return {
      kind: 'tool_only_model',
      hint: allowSwitchFreeRouter
        ? '目前選用的模型為工具專用或非一般文字對話模型，建議一鍵改用免費自動路由（openrouter/free）。'
        : '目前選用的模型不支援一般文字對話輸出，請前往 AI 設定改選標準文字對話模型。',
      canSwitchFreeRouter: allowSwitchFreeRouter,
      canRetry: true,
    };
  }

  // 5. 上下文超過長度上限
  if (
    /\bhttp\s*413\b|context\s+length|maximum\s+context|too\s+many\s+tokens|token\s+limit|context_length_exceeded|prompt\s+is\s+too\s+long|request\s+too\s+large|exceeds\s+the\s+maximum/i.test(
      msg
    ) ||
    msg.includes('上下文過長') ||
    msg.includes('超過長度上限')
  ) {
    return {
      kind: 'context_too_long',
      hint: '本次提問與附帶文件超出模型上下文上限，建議開啟新對話、精簡內容或切換較長上下文模型後重試。',
      canSwitchFreeRouter: allowSwitchFreeRouter,
      canRetry: true,
    };
  }

  // 6. 速率限制（429）
  if (
    /\bhttp\s*429\b|\b429\b|rate[\s-]*limit|too\s+many\s+requests|requests\s+per\s+minute|quota\s+exceeded/i.test(
      msg
    ) ||
    msg.includes('速率限制') ||
    msg.includes('頻率上限')
  ) {
    return {
      kind: 'rate_limit',
      hint: allowSwitchFreeRouter
        ? '此免費模型目前上游請求擁擠（觸發速率限制），建議稍候重試或改用免費自動路由分流。'
        : '上游通道目前觸發速率限制，請稍候片刻再點擊重試。',
      canSwitchFreeRouter: allowSwitchFreeRouter,
      canRetry: true,
    };
  }

  // 7. 上游供應商異常／逾時／無可用節點（5xx / Provider error）
  if (
    /\bhttp\s*5\d\d\b|provider\s+returned\s+error|bad\s+gateway|service\s+unavailable|gateway\s+timeout|overloaded|no\s+endpoints\s+found|upstream|empty\s+stream|timed\s*out|\btimeout\b/i.test(
      msg
    ) ||
    msg.includes('無法連線至 ai 供應商') ||
    msg.includes('空串流') ||
    msg.includes('上游免費模型') ||
    msg.includes('暫時無法回應')
  ) {
    return {
      kind: 'provider_error',
      hint: allowSwitchFreeRouter
        ? '上游模型節點目前暫時異常或無回應，建議重試或切換至免費自動路由由系統自動分流。'
        : '上游 AI 供應商目前暫時不穩定或逾時，請稍候片刻再試。',
      canSwitchFreeRouter: allowSwitchFreeRouter,
      canRetry: true,
    };
  }

  return {
    kind: 'generic',
    hint: allowSwitchFreeRouter
      ? '請求未成功完成，可點擊重試、改用免費自動路由，或檢查 AI / OpenRouter 設定。'
      : '請求未成功完成，可點擊重試或檢查 AI / OpenRouter 設定。',
    canSwitchFreeRouter: allowSwitchFreeRouter,
    canRetry: true,
  };
}
