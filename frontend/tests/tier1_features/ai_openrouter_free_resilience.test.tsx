import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { h, render } from 'preact';
import { act } from 'preact/test-utils';
import '../test_helpers';
import {
  OPENROUTER_FREE_ROUTER_ID,
  OPENROUTER_PRIVACY_SETTINGS_URL,
  isUnsupportedChatModel,
  filterAndSortSelectableAIModels,
  formatModelContextLength,
  buildCleanChatHistory,
  classifyAIErrorGuidance,
} from '../../src/utils/aiModels';
import { ApiService } from '../../src/services/api';
import { LocalDocStore } from '../../src/services/idb';
import { AIAssistant } from '../../src/components/AI/AIAssistant';
import { WorkspaceSettings } from '../../src/components/Settings/WorkspaceSettings';
import { currentUser, currentWorkspaceId, token } from '../../src/state/auth';
import { currentDoc, workspaceMeta, resetWorkspaceDocCaches } from '../../src/state/docs';
import {
  activeView,
  aiAvailableModels,
  aiCustomConfig,
  saveAiCustomConfig,
  settingsTargetMenu,
  showAISidebar,
  showWorkspaceSettingsModal,
  toastMessage,
} from '../../src/state/ui';
import type { AIModelOption, Document } from '../../src/types';

const flushAsync = (ms = 30) => new Promise((r) => setTimeout(r, ms));

function createSSEStream(chunks: string[]): ReadableStream<Uint8Array> {
  const encoder = new TextEncoder();
  return new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) {
        controller.enqueue(encoder.encode(chunk));
      }
      controller.close();
    },
  });
}

describe('OpenRouter Free 模型韌性、目錄清理與前端互動完整回歸測試', () => {
  let container: HTMLDivElement;

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
    localStorage.clear();
    vi.restoreAllMocks();

    token.value = 'jwt-or-free-test';
    currentWorkspaceId.value = 'ws-or-free';
    currentUser.value = {
      id: 'usr-or-free',
      email: 'tester@nraft.do',
      displayName: 'Tester',
      workspaces: ['ws-or-free'],
    };
    resetWorkspaceDocCaches();
    currentDoc.value = null;
    activeView.value = 'explorer';
    showAISidebar.value = true;
    showWorkspaceSettingsModal.value = false;
    settingsTargetMenu.value = null;
    toastMessage.value = null;
    aiAvailableModels.value = [];

    workspaceMeta.value = {
      workspaceId: 'ws-or-free',
      name: 'OpenRouter 測試空間',
      folders: [],
      docMeta: {},
      settings: {},
    } as any;

    saveAiCustomConfig({
      aiProvider: 'openrouter',
      aiBaseUrl: 'https://openrouter.ai/api/v1',
      aiKey: 'sk-or-v1-test-key',
      aiModel: 'prime-intellect/intellect-4:free',
    });

    vi.spyOn(ApiService, 'listAIConversations').mockResolvedValue([]);
    vi.spyOn(ApiService, 'saveAIConversation').mockImplementation(async (_ws, conv) => conv);
    vi.spyOn(ApiService, 'markAIConversationOpened').mockResolvedValue(null);
    vi.spyOn(ApiService, 'deleteAIConversation').mockResolvedValue(true);
    vi.spyOn(ApiService, 'updateSettings').mockImplementation(async (_ws, payload: any) => ({
      data: {
        ...(workspaceMeta.value || { workspaceId: 'ws-or-free', name: 'OpenRouter 測試空間', folders: [], docMeta: {} }),
        settings: {
          ...(workspaceMeta.value?.settings || {}),
          ...(payload?.settings || {}),
        },
      },
    }));
  });

  afterEach(() => {
    render(null, container);
    container.remove();
    vi.restoreAllMocks();
    localStorage.clear();
    aiAvailableModels.value = [];
    currentDoc.value = null;
    token.value = null;
    currentUser.value = null;
  });

  // =========================================================================
  // 1. aiModels.ts 純函式完整覆蓋
  // =========================================================================
  describe('1. aiModels.ts 純函式', () => {
    it('isUnsupportedChatModel 攔截工具專用、實驗別名、非文字與安全審核模型，並保留正常對話模型', () => {
      // 必須攔截的非對話／地雷模型
      expect(isUnsupportedChatModel('scaledown/toolcall:free')).toBe(true);
      expect(isUnsupportedChatModel('scaledown/toolcall-fast:free')).toBe(true);
      expect(isUnsupportedChatModel('~recursive/flint-latest:free')).toBe(true);
      expect(isUnsupportedChatModel('~z-ai/glm-latest:free')).toBe(true);
      expect(isUnsupportedChatModel('google/lyria-4')).toBe(true);
      expect(isUnsupportedChatModel('meta-llama/llama-guard-3:free')).toBe(true);
      expect(isUnsupportedChatModel('google/shieldgemma-9b:free')).toBe(true);
      expect(isUnsupportedChatModel('openai/gpt-oss-safeguard-20b:free')).toBe(true);
      expect(
        isUnsupportedChatModel({
          id: 'vendor/future-tool-only:free',
          name: 'Future Tool Router',
          supportedParameters: ['tools', 'tool_choice', 'parallel_tool_calls'],
        })
      ).toBe(true);
      expect(
        isUnsupportedChatModel({
          id: 'vendor/audio-gen:free',
          name: 'Audio Synth',
          modality: 'text->audio',
          outputModalities: ['audio'],
        })
      ).toBe(true);

      // 必須保留的正常對話模型
      expect(isUnsupportedChatModel('openrouter/free')).toBe(false);
      expect(isUnsupportedChatModel('google/gemma-4-31b-it:free')).toBe(false);
      expect(isUnsupportedChatModel('prime-intellect/intellect-4:free')).toBe(false);
      expect(isUnsupportedChatModel('anthropic/claude-3.5-sonnet')).toBe(false);
      expect(
        isUnsupportedChatModel({
          id: 'qwen/qwen3-coder:free',
          name: 'Qwen 3 Coder (free)',
          modality: 'text->text',
          outputModalities: ['text'],
          supportedParameters: ['temperature', 'max_tokens', 'tools'],
        })
      ).toBe(false);
    });

    it('filterAndSortSelectableAIModels 過濾不支援模型、置頂 openrouter/free 並維持其餘相對順序', () => {
      const raw: AIModelOption[] = [
        {
          id: 'anthropic/claude-3.5-sonnet',
          name: 'Claude 3.5 Sonnet',
          pricing: { promptPerMillion: '$3', completionPerMillion: '$15', isFree: false },
        },
        {
          id: 'scaledown/toolcall:free',
          name: 'Scaledown Toolcall',
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
        {
          id: 'prime-intellect/intellect-4:free',
          name: 'Prime Intellect 4 (free)',
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
        {
          id: '~recursive/flint-latest:free',
          name: 'Flint Alias',
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
        {
          id: 'google/lyria-4',
          name: 'Google Lyria 4',
          outputModalities: ['audio'],
        },
        {
          id: 'google/gemma-4-31b-it:free',
          name: 'Google Gemma 4 31B (free)',
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
        {
          id: 'openrouter/free',
          name: 'OpenRouter: Free Models Router',
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
        {
          id: 'meta-llama/llama-guard-3:free',
          name: 'Llama Guard 3',
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
        {
          id: 'deepseek/deepseek-r1:free',
          name: 'DeepSeek R1 (free)',
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
      ];

      const allSelectable = filterAndSortSelectableAIModels(raw, { provider: 'openrouter' });
      expect(allSelectable.map((m) => m.id)).toEqual([
        'openrouter/free',
        'anthropic/claude-3.5-sonnet',
        'prime-intellect/intellect-4:free',
        'google/gemma-4-31b-it:free',
        'deepseek/deepseek-r1:free',
      ]);

      const freeOnly = filterAndSortSelectableAIModels(raw, { provider: 'openrouter', freeOnly: true });
      expect(freeOnly.map((m) => m.id)).toEqual([
        'openrouter/free',
        'prime-intellect/intellect-4:free',
        'google/gemma-4-31b-it:free',
        'deepseek/deepseek-r1:free',
      ]);
    });

    it('formatModelContextLength 正確格式化 M / K 與非法值邊界', () => {
      expect(formatModelContextLength(1048576)).toBe('1M');
      expect(formatModelContextLength(2097152)).toBe('2M');
      expect(formatModelContextLength(1000000)).toBe('1M');
      expect(formatModelContextLength(1500000)).toBe('1.5M');
      expect(formatModelContextLength(262144)).toBe('262K');
      expect(formatModelContextLength(200000)).toBe('200K');
      expect(formatModelContextLength(131072)).toBe('131K');
      expect(formatModelContextLength(512)).toBe('512');
      expect(formatModelContextLength(0)).toBe('');
      expect(formatModelContextLength(-100)).toBe('');
      expect(formatModelContextLength(Number.NaN)).toBe('');
      expect(formatModelContextLength(undefined)).toBe('');
    });

    it('buildCleanChatHistory 剔除歡迎與失敗輪次（含其前置失敗 user），並合併相鄰同角色', () => {
      const history = buildCleanChatHistory(
        [
          { id: 'welcome', role: 'ai', content: '歡迎使用', isWelcome: true },
          { id: 'u-ok-1', role: 'user', content: '第一輪成功提問' },
          { id: 'a-ok-1', role: 'ai', content: '第一輪成功回覆' },
          { id: 'u-fail-1', role: 'user', content: '失敗提問 A' },
          { id: 'a-fail-1', role: 'ai', content: '呼叫 AI 失敗：HTTP 429', isError: true },
          { id: 'u-fail-2', role: 'user', content: '失敗提問 B' },
          { id: 'a-fail-2', role: 'ai', content: '呼叫 AI 失敗：HTTP 502', isError: true },
          { id: 'u-merge-1', role: 'user', content: '連續提問一', images: [{ dataUrl: 'data:image/png;base64,A' }, { dataUrl: 'data:image/png;base64,B' }] },
          { id: 'u-merge-2', role: 'user', content: '連續提問二', images: ['data:image/png;base64,C', 'data:image/png;base64,D', 'data:image/png;base64,E'] },
          { id: 'a-ok-2', role: 'ai', content: '合併後成功回覆' },
          { id: 'a-ok-3', role: 'ai', content: '補充段落' },
        ],
        8
      );

      expect(history).toEqual([
        { role: 'user', content: '第一輪成功提問', images: undefined },
        { role: 'assistant', content: '第一輪成功回覆', images: undefined },
        {
          role: 'user',
          content: '連續提問一\n\n連續提問二',
          images: [
            'data:image/png;base64,B',
            'data:image/png;base64,C',
            'data:image/png;base64,D',
            'data:image/png;base64,E',
          ],
        },
        { role: 'assistant', content: '合併後成功回覆\n\n補充段落', images: undefined },
      ]);
      // 驗證失敗提問完全不殘留
      const joined = history.map((h) => h.content).join('\n');
      expect(joined).not.toContain('失敗提問 A');
      expect(joined).not.toContain('失敗提問 B');
    });

    it('classifyAIErrorGuidance 完整覆蓋 7 種錯誤類型與切換免費路由權限', () => {
      const dataPolicy = classifyAIErrorGuidance(
        'AI API 呼叫失敗 (HTTP 404): No endpoints found matching your data policy (Free model publication).',
        { provider: 'openrouter', model: 'google/gemma-4-31b-it:free' }
      );
      expect(dataPolicy.kind).toBe('data_policy');
      expect(dataPolicy.privacyUrl).toBe(OPENROUTER_PRIVACY_SETTINGS_URL);
      expect(dataPolicy.canSwitchFreeRouter).toBe(false);
      expect(dataPolicy.canRetry).toBe(true);

      const rateLimit = classifyAIErrorGuidance(
        'AI API 呼叫失敗 (HTTP 429): Rate limit exceeded: free-models-per-min',
        { provider: 'openrouter', model: 'prime-intellect/intellect-4:free' }
      );
      expect(rateLimit.kind).toBe('rate_limit');
      expect(rateLimit.canSwitchFreeRouter).toBe(true);
      expect(rateLimit.canRetry).toBe(true);

      const rateLimitAlreadyRouter = classifyAIErrorGuidance(
        'AI API 呼叫失敗 (HTTP 429): Too many requests',
        { provider: 'openrouter', model: OPENROUTER_FREE_ROUTER_ID }
      );
      expect(rateLimitAlreadyRouter.kind).toBe('rate_limit');
      expect(rateLimitAlreadyRouter.canSwitchFreeRouter).toBe(false);

      const ctxLong = classifyAIErrorGuidance(
        'AI API 呼叫失敗 (HTTP 413): context_length_exceeded - prompt is too long',
        { provider: 'openrouter', model: 'google/gemma-4-31b-it:free' }
      );
      expect(ctxLong.kind).toBe('context_too_long');
      expect(ctxLong.canSwitchFreeRouter).toBe(true);

      const toolOnly = classifyAIErrorGuidance(
        'AI API 呼叫失敗 (HTTP 400): tools must be provided for scaledown/toolcall:free',
        { provider: 'openrouter', model: 'scaledown/toolcall:free' }
      );
      expect(toolOnly.kind).toBe('tool_only_model');
      expect(toolOnly.canSwitchFreeRouter).toBe(true);

      const authErr = classifyAIErrorGuidance(
        'AI API 呼叫失敗 (HTTP 401): Invalid OpenRouter key',
        { provider: 'openrouter', model: 'prime-intellect/intellect-4:free' }
      );
      expect(authErr.kind).toBe('auth');
      expect(authErr.canSwitchFreeRouter).toBe(false);

      const billingErr = classifyAIErrorGuidance(
        'AI API 呼叫失敗 (HTTP 402): Insufficient credits',
        { provider: 'openrouter', model: 'anthropic/claude-3.5-sonnet' }
      );
      expect(billingErr.kind).toBe('billing');
      expect(billingErr.canSwitchFreeRouter).toBe(true);

      const providerErr = classifyAIErrorGuidance(
        'Provider returned error — [DeepInfra] upstream overloaded',
        { provider: 'openrouter', model: 'prime-intellect/intellect-4:free' }
      );
      expect(providerErr.kind).toBe('provider_error');
      expect(providerErr.canSwitchFreeRouter).toBe(true);
    });
  });

  // =========================================================================
  // 2. ApiService.streamAIChat 實測 SSE 解析、標頭與錯誤攔截
  // =========================================================================
  describe('2. ApiService.streamAIChat', () => {
    it('HTTP 200 讀取 X-AI-Resolved-Model 與 X-AI-Fallback-From 並觸發 onMeta', async () => {
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
        new Response(
          createSSEStream([
            'data: {"choices":[{"delta":{"content":"自動備援"}}]}\n\n',
            'data: {"choices":[{"delta":{"content":"回覆成功"}}]}\n\n',
            'data: [DONE]\n\n',
          ]),
          {
            status: 200,
            headers: {
              'Content-Type': 'text/event-stream',
              'X-AI-Resolved-Model': 'openrouter/free',
              'X-AI-Fallback-From': 'prime-intellect/intellect-4:free',
            },
          }
        )
      );

      const chunks: string[] = [];
      const onMeta = vi.fn();
      const onDone = vi.fn();
      const onError = vi.fn();

      await ApiService.streamAIChat(
        'ws-or-free',
        {
          action: 'qa',
          prompt: '測試備援標頭',
          provider: 'openrouter',
          apiKey: 'sk-or-v1-test',
          model: 'prime-intellect/intellect-4:free',
        },
        (c) => chunks.push(c),
        onDone,
        onError,
        undefined,
        { onMeta }
      );

      expect(fetchSpy).toHaveBeenCalledTimes(1);
      expect(onMeta).toHaveBeenCalledTimes(1);
      expect(onMeta).toHaveBeenCalledWith({
        resolvedModel: 'openrouter/free',
        fallbackFrom: 'prime-intellect/intellect-4:free',
      });
      expect(chunks.join('')).toBe('自動備援回覆成功');
      expect(onDone).toHaveBeenCalledTimes(1);
      expect(onError).not.toHaveBeenCalled();
    });

    it('SSE 200 內嵌 error JSON（含 metadata.provider_name 與 raw JSON）正確觸發 onError 並保留真實上游詳情', async () => {
      vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
        new Response(
          createSSEStream([
            ': OPENROUTER PROCESSING\n\n',
            'data: {"error":{"message":"Provider returned error","metadata":{"provider_name":"DeepInfra","raw":"{\\"error\\":{\\"message\\":\\"upstream rate limited\\"}}"}}}\n\n',
          ]),
          {
            status: 200,
            headers: { 'Content-Type': 'text/event-stream' },
          }
        )
      );

      const onChunk = vi.fn();
      const onDone = vi.fn();
      const onError = vi.fn();

      await ApiService.streamAIChat(
        'ws-or-free',
        {
          action: 'qa',
          prompt: '觸發 SSE 內嵌錯誤',
          provider: 'openrouter',
          apiKey: 'sk-or-v1-test',
          model: 'deepseek/deepseek-r1:free',
        },
        onChunk,
        onDone,
        onError
      );

      expect(onError).toHaveBeenCalledTimes(1);
      expect(onDone).not.toHaveBeenCalled();
      const errMsg = String(onError.mock.calls[0][0]?.message || '');
      expect(errMsg).toContain('Provider returned error');
      expect(errMsg).toContain('DeepInfra');
      expect(errMsg).toContain('upstream rate limited');
      expect(errMsg).not.toContain('外部 AI 模型未返回文字內容');
    });

    it('僅輸出 delta.reasoning 無 delta.content 的推理模型不誤判失敗且完整輸出內容', async () => {
      vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
        new Response(
          createSSEStream([
            'data: {"choices":[{"delta":{"reasoning":"步驟一：分析條件；"}}]}\n\n',
            'data: {"choices":[{"delta":{"reasoning":"步驟二：得出結論。"}}]}\n\n',
            'data: [DONE]\n\n',
          ]),
          {
            status: 200,
            headers: { 'Content-Type': 'text/event-stream' },
          }
        )
      );

      const chunks: string[] = [];
      const onDone = vi.fn();
      const onError = vi.fn();

      await ApiService.streamAIChat(
        'ws-or-free',
        {
          action: 'qa',
          prompt: '推理題目',
          provider: 'openrouter',
          apiKey: 'sk-or-v1-test',
          model: 'deepseek/deepseek-r1:free',
        },
        (c) => chunks.push(c),
        onDone,
        onError
      );

      expect(onError).not.toHaveBeenCalled();
      expect(onDone).toHaveBeenCalledTimes(1);
      expect(chunks.join('')).toBe('步驟一：分析條件；步驟二：得出結論。');
    });
  });

  // =========================================================================
  // 3. AIAssistant 完整互動驗證
  // =========================================================================
  describe('3. AIAssistant 完整互動', () => {
    it('舊 localStorage 存有 scaledown/toolcall:free 時開啟面板自動自癒修正為 openrouter/free', async () => {
      saveAiCustomConfig({
        aiProvider: 'openrouter',
        aiBaseUrl: 'https://openrouter.ai/api/v1',
        aiKey: 'sk-or-v1-legacy',
        aiModel: 'scaledown/toolcall:free',
        aiReasoningEffort: 'high',
      });
      workspaceMeta.value = {
        ...workspaceMeta.value!,
        settings: {
          aiProvider: 'openrouter',
          aiBaseUrl: 'https://openrouter.ai/api/v1',
          aiKey: 'sk-or-v1-legacy',
          aiModel: 'scaledown/toolcall:free',
        },
      };

      await act(async () => {
        render(h(AIAssistant, {}), container);
      });
      await act(async () => {
        await flushAsync(30);
      });

      expect(aiCustomConfig.value.aiModel).toBe(OPENROUTER_FREE_ROUTER_ID);
      expect(aiCustomConfig.value.aiReasoningEffort).toBe('');
      const persisted = JSON.parse(localStorage.getItem('nraft_ai_config') || '{}');
      expect(persisted.aiModel).toBe(OPENROUTER_FREE_ROUTER_ID);
      expect(workspaceMeta.value?.settings?.aiModel).toBe(OPENROUTER_FREE_ROUTER_ID);
      const badge = container.querySelector('.nraft-ai-assistant__model-badge');
      expect(badge?.textContent).toContain('openrouter/free');
    });

    it('快速模型切換 Popover 點選 ai-quick-filter-free 濾除地雷模型且 openrouter/free 置頂具推薦與 FREE 徽章', async () => {
      aiAvailableModels.value = [
        {
          id: 'anthropic/claude-3.5-sonnet',
          name: 'Anthropic: Claude 3.5 Sonnet',
          contextLength: 200000,
          pricing: { promptPerMillion: '$3', completionPerMillion: '$15', isFree: false },
        },
        {
          id: 'scaledown/toolcall:free',
          name: 'Scaledown: Toolcall (free)',
          contextLength: 65536,
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
        {
          id: '~recursive/flint-latest:free',
          name: 'Recursive Flint Alias (free)',
          contextLength: 131072,
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
        {
          id: 'prime-intellect/intellect-4:free',
          name: 'Prime Intellect: Intellect 4 (free)',
          contextLength: 131072,
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
        {
          id: 'google/gemma-4-31b-it:free',
          name: 'Google: Gemma 4 31B IT (free)',
          contextLength: 262144,
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
        {
          id: 'openrouter/free',
          name: 'OpenRouter: Free Models Router',
          contextLength: 200000,
          pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
        },
      ];

      await act(async () => {
        render(h(AIAssistant, {}), container);
      });
      await act(async () => {
        await flushAsync(20);
      });

      const modelBadgeBtn = container.querySelector(
        '.nraft-ai-assistant__model-badge--interactive'
      ) as HTMLButtonElement;
      expect(modelBadgeBtn).toBeTruthy();

      await act(async () => {
        modelBadgeBtn.click();
      });

      const freeChip = container.querySelector('[data-testid="ai-quick-filter-free"]') as HTMLButtonElement;
      expect(freeChip).toBeTruthy();
      await act(async () => {
        freeChip.click();
      });

      const options = Array.from(container.querySelectorAll('.nraft-ai-model-popover__opt')) as HTMLElement[];
      const ids = options.map((el) => el.querySelector('.opt-id')?.textContent?.trim());
      expect(ids).toEqual([
        'openrouter/free',
        'prime-intellect/intellect-4:free',
        'google/gemma-4-31b-it:free',
      ]);
      expect(ids).not.toContain('scaledown/toolcall:free');
      expect(ids).not.toContain('~recursive/flint-latest:free');
      expect(ids).not.toContain('anthropic/claude-3.5-sonnet');

      // 首筆 openrouter/free 必須同時呈現推薦與 FREE 徽章
      const firstOpt = options[0];
      expect(firstOpt.querySelector('.opt-tag--recommended')?.textContent).toContain('推薦');
      expect(firstOpt.querySelector('.opt-tag--free')?.textContent?.trim()).toBe('FREE');
      expect(firstOpt.querySelector('.opt-tag--ctx')?.textContent?.trim()).toBe('200K');
    });

    it('連續兩次呼叫失敗後第三次成功，第三次傳給 streamAIChat 的 history 完全不含前兩次失敗的 user 提問', async () => {
      vi.spyOn(LocalDocStore, 'getAllDocs').mockResolvedValue([]);
      const streamSpy = vi
        .spyOn(ApiService, 'streamAIChat')
        .mockImplementationOnce(async (_ws, _req, _onChunk, _onDone, onError) => {
          onError(new Error('HTTP 429: Rate limit exceeded'));
        })
        .mockImplementationOnce(async (_ws, _req, _onChunk, _onDone, onError) => {
          onError(new Error('HTTP 502: Provider returned error'));
        })
        .mockImplementationOnce(async (_ws, _req, onChunk, onDone) => {
          onChunk('第三次終於成功回覆！');
          await onDone();
        });

      await act(async () => {
        render(h(AIAssistant, {}), container);
      });
      await act(async () => {
        await flushAsync(20);
      });

      const sendPrompt = async (text: string) => {
        const textarea = container.querySelector('.nraft-ai-assistant__textarea') as HTMLTextAreaElement;
        await act(async () => {
          textarea.value = text;
          textarea.dispatchEvent(new Event('input', { bubbles: true }));
        });
        await act(async () => {
          const sendBtn = container.querySelector('.nraft-ai-assistant__send-btn') as HTMLButtonElement;
          sendBtn.click();
          await flushAsync(35);
        });
      };

      await sendPrompt('第一次失敗提問');
      await sendPrompt('第二次失敗提問');
      await sendPrompt('第三次正常提問');

      expect(streamSpy).toHaveBeenCalledTimes(3);
      const thirdPayload = streamSpy.mock.calls[2][1];
      expect(thirdPayload.prompt).toBe('第三次正常提問');
      const thirdHistoryJson = JSON.stringify(thirdPayload.history || []);
      expect(thirdHistoryJson).not.toContain('第一次失敗提問');
      expect(thirdHistoryJson).not.toContain('第二次失敗提問');
      expect(thirdPayload.history).toBeUndefined();
      expect(container.textContent).toContain('第三次終於成功回覆！');
    });

    it('多篇超大文件（> 42,000 字元）在工作區範圍送出時安全節錄於 42,000 字元內、帶節錄標註且保留各篇標題', async () => {
      const longDocs: Document[] = [
        {
          id: 'big-1',
          workspaceId: 'ws-or-free',
          folderId: '',
          title: '系統架構白皮書',
          createdAt: 1000,
          updatedAt: 3000,
          blocks: [{ id: 'b1', type: 'paragraph', content: '架'.repeat(20000) }],
        },
        {
          id: 'big-2',
          workspaceId: 'ws-or-free',
          folderId: '',
          title: '年度營運報告',
          createdAt: 1000,
          updatedAt: 2000,
          blocks: [{ id: 'b2', type: 'paragraph', content: '營'.repeat(20000) }],
        },
        {
          id: 'big-3',
          workspaceId: 'ws-or-free',
          folderId: '',
          title: '資安稽核紀錄',
          createdAt: 1000,
          updatedAt: 1500,
          blocks: [{ id: 'b3', type: 'paragraph', content: '安'.repeat(20000) }],
        },
      ];

      workspaceMeta.value = {
        workspaceId: 'ws-or-free',
        name: '超大知識庫',
        folders: [],
        docMeta: {
          'big-1': { id: 'big-1', workspaceId: 'ws-or-free', title: '系統架構白皮書', updatedAt: 3000 },
          'big-2': { id: 'big-2', workspaceId: 'ws-or-free', title: '年度營運報告', updatedAt: 2000 },
          'big-3': { id: 'big-3', workspaceId: 'ws-or-free', title: '資安稽核紀錄', updatedAt: 1500 },
        },
        settings: {},
      } as any;

      vi.spyOn(LocalDocStore, 'getAllDocs').mockResolvedValue(longDocs);
      vi.spyOn(LocalDocStore, 'getDoc').mockImplementation(async (id) => longDocs.find((d) => d.id === id) || null);

      const streamSpy = vi
        .spyOn(ApiService, 'streamAIChat')
        .mockImplementationOnce(async (_ws, _req, onChunk, onDone) => {
          onChunk('已完成三篇超大文件摘要');
          await onDone();
        });

      await act(async () => {
        render(h(AIAssistant, {}), container);
      });
      await act(async () => {
        await flushAsync(30);
      });

      const textarea = container.querySelector('.nraft-ai-assistant__textarea') as HTMLTextAreaElement;
      await act(async () => {
        textarea.value = '請統整工作區所有文件重點';
        textarea.dispatchEvent(new Event('input', { bubbles: true }));
      });
      await act(async () => {
        (container.querySelector('.nraft-ai-assistant__send-btn') as HTMLButtonElement).click();
        await flushAsync(45);
      });

      expect(streamSpy).toHaveBeenCalledTimes(1);
      const sentDocText = streamSpy.mock.calls[0][1].docText || '';
      expect(sentDocText.length).toBeGreaterThan(1000);
      expect(sentDocText.length).toBeLessThanOrEqual(42000);
      expect(sentDocText).toContain('（已節錄）');
      expect(sentDocText).toContain('工作區文件上下文過長，已依各篇比例節錄重點');
      expect(sentDocText).toContain('系統架構白皮書');
      expect(sentDocText).toContain('年度營運報告');
      expect(sentDocText).toContain('資安稽核紀錄');
    });

    it('onMeta 回報備援時渲染 ai-fallback-model-badge 透明呈現實際模型', async () => {
      vi.spyOn(LocalDocStore, 'getAllDocs').mockResolvedValue([]);
      vi.spyOn(ApiService, 'streamAIChat').mockImplementationOnce(
        async (_ws, _req, onChunk, onDone, _onError, _signal, options) => {
          options?.onMeta?.({
            resolvedModel: 'openrouter/free',
            fallbackFrom: 'prime-intellect/intellect-4:free',
          });
          onChunk('備援後的穩定回覆內容');
          await onDone();
        }
      );

      await act(async () => {
        render(h(AIAssistant, {}), container);
      });
      await act(async () => {
        await flushAsync(20);
      });

      const textarea = container.querySelector('.nraft-ai-assistant__textarea') as HTMLTextAreaElement;
      await act(async () => {
        textarea.value = '請給我分析';
        textarea.dispatchEvent(new Event('input', { bubbles: true }));
      });
      await act(async () => {
        (container.querySelector('.nraft-ai-assistant__send-btn') as HTMLButtonElement).click();
        await flushAsync(35);
      });

      const fallbackBadge = container.querySelector('[data-testid="ai-fallback-model-badge"]');
      expect(fallbackBadge).toBeTruthy();
      expect(fallbackBadge?.textContent).toContain('openrouter/free');
      expect(container.textContent).toContain('備援後的穩定回覆內容');
    });

    it('錯誤氣泡：data_policy 404 顯示隱私連結；429 / Provider Error 顯示一鍵切免費自動路由並點擊立即切換重試成功', async () => {
      vi.spyOn(LocalDocStore, 'getAllDocs').mockResolvedValue([]);
      const streamSpy = vi
        .spyOn(ApiService, 'streamAIChat')
        // 第 1 次：404 data policy
        .mockImplementationOnce(async (_ws, _req, _onChunk, _onDone, onError) => {
          onError(
            new Error(
              'AI API 呼叫失敗 (HTTP 404): No endpoints found matching your data policy (Free model publication).'
            )
          );
        })
        // 第 2 次：429 / Provider returned error
        .mockImplementationOnce(async (_ws, _req, _onChunk, _onDone, onError) => {
          onError(
            new Error(
              'AI API 呼叫失敗 (HTTP 429): Provider returned error — [DeepInfra] upstream rate limited'
            )
          );
        })
        // 第 3 次：點擊「改用免費自動路由（openrouter/free）」後自動觸發的重試
        .mockImplementationOnce(async (_ws, _req, onChunk, onDone) => {
          onChunk('已透過 openrouter/free 自動路由完成重試！');
          await onDone();
        });

      await act(async () => {
        render(h(AIAssistant, {}), container);
      });
      await act(async () => {
        await flushAsync(20);
      });

      const sendPrompt = async (text: string) => {
        const textarea = container.querySelector('.nraft-ai-assistant__textarea') as HTMLTextAreaElement;
        await act(async () => {
          textarea.value = text;
          textarea.dispatchEvent(new Event('input', { bubbles: true }));
        });
        await act(async () => {
          (container.querySelector('.nraft-ai-assistant__send-btn') as HTMLButtonElement).click();
          await flushAsync(35);
        });
      };

      // A. data_policy 404 驗證
      await sendPrompt('檢查隱私設定錯誤');
      const privacyLink = container.querySelector('[data-testid="ai-error-privacy-link"]') as HTMLAnchorElement;
      expect(privacyLink).toBeTruthy();
      expect(privacyLink.getAttribute('href')).toBe('https://openrouter.ai/settings/privacy');
      expect(container.querySelector('[data-testid="ai-error-retry-btn"]')).toBeTruthy();
      expect(
        Array.from(container.querySelectorAll('button')).some((b) =>
          b.textContent?.includes('檢查 AI / OpenRouter 設定')
        )
      ).toBe(true);
      expect(container.querySelector('[data-testid="ai-error-switch-free-router-btn"]')).toBeNull();

      // B. 429 / Provider Error 驗證 + 點擊一鍵切免費自動路由並重試
      await sendPrompt('分析季度指標');
      const switchBtn = container.querySelector(
        '[data-testid="ai-error-switch-free-router-btn"]'
      ) as HTMLButtonElement;
      const retryBtns = container.querySelectorAll('[data-testid="ai-error-retry-btn"]');
      expect(switchBtn).toBeTruthy();
      expect(retryBtns.length).toBeGreaterThanOrEqual(2);
      expect(
        Array.from(container.querySelectorAll('button')).some((b) =>
          b.textContent?.includes('檢查 AI / OpenRouter 設定')
        )
      ).toBe(true);

      await act(async () => {
        switchBtn.click();
        await flushAsync(40);
      });

      expect(aiCustomConfig.value.aiModel).toBe(OPENROUTER_FREE_ROUTER_ID);
      expect(streamSpy).toHaveBeenCalledTimes(3);
      expect(streamSpy.mock.calls[2][1].model).toBe(OPENROUTER_FREE_ROUTER_ID);
      expect(streamSpy.mock.calls[2][1].prompt).toBe('分析季度指標');
      expect(container.textContent).toContain('已透過 openrouter/free 自動路由完成重試！');
    });
  });

  // =========================================================================
  // 4. WorkspaceSettings AI 分頁過濾、置頂與預設模型挑選
  // =========================================================================
  describe('4. WorkspaceSettings AI 分頁', () => {
    it('開啟 ai 分頁自動拉取模型時過濾地雷與 ~ 別名、免費篩選置頂 openrouter/free，無預設付費模型時自動選 openrouter/free', async () => {
      saveAiCustomConfig({
        aiProvider: 'openrouter',
        aiBaseUrl: 'https://openrouter.ai/api/v1',
        aiKey: 'sk-or-v1-settings',
        aiModel: '',
      });

      vi.spyOn(ApiService, 'listWorkspaces').mockResolvedValue([]);
      const fetchModelsSpy = vi.spyOn(ApiService, 'fetchAIModels').mockResolvedValue({
        provider: 'openrouter',
        baseUrl: 'https://openrouter.ai/api/v1',
        count: 6,
        models: [
          {
            id: 'scaledown/toolcall:free',
            name: 'Scaledown: Toolcall (free)',
            contextLength: 65536,
            pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
          },
          {
            id: '~recursive/flint-latest:free',
            name: 'Recursive Flint Alias (free)',
            contextLength: 131072,
            pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
          },
          {
            id: 'prime-intellect/intellect-4:free',
            name: 'Prime Intellect: Intellect 4 (free)',
            contextLength: 131072,
            pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
          },
          {
            id: 'google/lyria-4',
            name: 'Google: Lyria 4',
            outputModalities: ['audio'],
          },
          {
            id: 'google/gemma-4-31b-it:free',
            name: 'Google: Gemma 4 31B IT (free)',
            contextLength: 262144,
            pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
          },
          {
            id: 'openrouter/free',
            name: 'OpenRouter: Free Models Router',
            contextLength: 200000,
            pricing: { promptPerMillion: '$0', completionPerMillion: '$0', isFree: true },
          },
        ],
      });

      settingsTargetMenu.value = 'ai';
      await act(async () => {
        render(
          h(WorkspaceSettings, {
            onClose: vi.fn(),
            onSaveAiSettings: vi.fn(),
          }),
          container
        );
      });
      await act(async () => {
        await flushAsync(45);
      });

      expect(fetchModelsSpy).toHaveBeenCalledTimes(1);

      // 不得出現 scaledown/toolcall:free、~recursive/flint-latest:free、google/lyria-4
      expect(container.textContent).not.toContain('scaledown/toolcall:free');
      expect(container.textContent).not.toContain('~recursive/flint-latest:free');
      expect(container.textContent).not.toContain('google/lyria-4');

      // 找不到預設付費模型時自動挑選 openrouter/free 而非 models[0]
      const modelInput = container.querySelector('#nraft-ai-model-id') as HTMLInputElement;
      expect(modelInput.value).toBe(OPENROUTER_FREE_ROUTER_ID);
      expect(aiCustomConfig.value.aiModel).toBe(OPENROUTER_FREE_ROUTER_ID);

      // 切換「免費」篩選 chip，確認 openrouter/free 置頂
      const freeFilterBtn = Array.from(container.querySelectorAll('.nraft-ai-filter-chip')).find(
        (b) => b.textContent?.trim() === '免費'
      ) as HTMLButtonElement;
      expect(freeFilterBtn).toBeTruthy();
      await act(async () => {
        freeFilterBtn.click();
      });

      const modelItems = Array.from(container.querySelectorAll('.nraft-ai-model-item')) as HTMLElement[];
      const itemIds = modelItems.map((el) => el.querySelector('.nraft-ai-model-item__id')?.textContent?.trim());
      expect(itemIds).toEqual([
        'openrouter/free',
        'prime-intellect/intellect-4:free',
        'google/gemma-4-31b-it:free',
      ]);
    });
  });
});
