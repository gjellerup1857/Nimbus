import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { h } from 'preact';
import { mountComponent, waitNextTick } from '../test_helpers';
import { WorkspaceMembersModal } from '../../src/components/Workspace/WorkspaceMembersModal';
import { ApiService } from '../../src/services/api';
import { toastMessage } from '../../src/state/ui';
import { WorkspaceItem, WorkspaceMember } from '../../src/types';

const BASE_MEMBERS: WorkspaceMember[] = [
  {
    email: 'owner@example.com',
    name: 'Owner',
    role: 'owner',
    joinedAt: 1700000000000,
  },
];

const TEAM_WORKSPACE: WorkspaceItem = {
  id: 'ws-team-invite',
  name: '核心研發團隊',
  type: 'team',
  ownerEmail: 'owner@example.com',
  role: 'owner',
  memberCount: 1,
  members: BASE_MEMBERS,
  isDefault: false,
};

function inputText(input: HTMLInputElement, value: string) {
  input.value = value;
  input.dispatchEvent(new Event('input', { bubbles: true }));
}

describe('WorkspaceMembersModal 邀請信寄送結果與警示回饋測試', () => {
  let unmountFn: (() => void) | null = null;
  let clipboardWriteSpy: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    vi.restoreAllMocks();
    toastMessage.value = null;
    clipboardWriteSpy = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText: clipboardWriteSpy },
    });
    vi.spyOn(ApiService, 'getWorkspaceMembers').mockResolvedValue(BASE_MEMBERS);
  });

  afterEach(() => {
    if (unmountFn) {
      unmountFn();
      unmountFn = null;
    }
    vi.restoreAllMocks();
    toastMessage.value = null;
  });

  it('TC-WS-INVITE-01: 郵件寄送失敗時顯示警告卡片、role="alert" 失敗說明、警示 Toast 並保留 Magic Link 複製功能', async () => {
    const inviteeEmail = 'teammate@example.com';
    const magicLink = 'https://nraft.do/#invite=tok-fail-01';
    const mailError = '邀請郵件發送失敗，請改用邀請連結或稍後重試';
    const updatedMembers: WorkspaceMember[] = [
      ...BASE_MEMBERS,
      { email: inviteeEmail, name: 'teammate', role: 'editor', joinedAt: 1700000010000 },
    ];

    const inviteSpy = vi.spyOn(ApiService, 'inviteWorkspaceMember').mockResolvedValue({
      members: updatedMembers,
      magicLink,
      emailSent: false,
      error: mailError,
    });
    const onMembersUpdated = vi.fn();

    const { container, unmount } = mountComponent(
      h(WorkspaceMembersModal, {
        workspace: TEAM_WORKSPACE,
        currentWorkspaceId: TEAM_WORKSPACE.id,
        onClose: vi.fn(),
        onMembersUpdated,
      })
    );
    unmountFn = unmount;
    await waitNextTick(20);

    const emailInput = container.querySelector('.invite-email-input') as HTMLInputElement;
    const form = container.querySelector('form.ws-invite-card') as HTMLFormElement;
    expect(emailInput).not.toBeNull();
    expect(form).not.toBeNull();

    inputText(emailInput, inviteeEmail);
    await waitNextTick();

    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await waitNextTick(30);

    expect(inviteSpy).toHaveBeenCalledWith(TEAM_WORKSPACE.id, inviteeEmail, 'teammate', 'editor');
    expect(onMembersUpdated).toHaveBeenCalledWith(updatedMembers);

    const card = container.querySelector('[data-testid="ws-magic-link-card"]') as HTMLElement | null;
    expect(card).not.toBeNull();
    expect(card!.getAttribute('data-email-sent')).toBe('false');
    expect(card!.classList.contains('ws-magic-link-card--warning')).toBe(true);
    expect(card!.classList.contains('ws-magic-link-card--sent')).toBe(false);

    // 狀態文案明確提示未寄出，絕不顯示已寄出假象
    expect(card!.textContent).toContain('邀請已建立，但邀請信未寄出');
    expect(card!.textContent).not.toContain('已寄出電子郵件邀請');

    // role="alert" 區塊清楚顯示後端回傳的失敗原因
    const notice = card!.querySelector('.ws-magic-link-card__notice[role="alert"]') as HTMLElement | null;
    expect(notice).not.toBeNull();
    expect(notice!.textContent).toContain(mailError);

    // Toast 明確反映郵件寄送失敗訊息（不重複前綴）
    expect(toastMessage.value?.text).toBe(`邀請已建立：${mailError}`);

    // 保留唯讀 Magic Link 輸入框與一鍵複製按鈕並可實際複製
    const linkInput = card!.querySelector('.ws-magic-link-card__input') as HTMLInputElement | null;
    const copyBtn = card!.querySelector('.ws-magic-link-card__copy-btn') as HTMLButtonElement | null;
    expect(linkInput).not.toBeNull();
    expect(linkInput!.readOnly).toBe(true);
    expect(linkInput!.value).toBe(magicLink);
    expect(copyBtn).not.toBeNull();
    expect(copyBtn!.disabled).toBe(false);

    copyBtn!.click();
    await waitNextTick();
    expect(clipboardWriteSpy).toHaveBeenCalledTimes(1);
    expect(clipboardWriteSpy).toHaveBeenCalledWith(magicLink);
    expect(copyBtn!.textContent).toContain('已複製');
  });

  it('TC-WS-INVITE-02: 郵件寄送失敗且未回傳 error 明細時顯示預設警告與手動複製引導', async () => {
    const inviteeEmail = 'fallback@example.com';
    const magicLink = 'https://nraft.do/#invite=tok-fallback-02';

    vi.spyOn(ApiService, 'inviteWorkspaceMember').mockResolvedValue({
      members: [
        ...BASE_MEMBERS,
        { email: inviteeEmail, name: 'fallback', role: 'editor', joinedAt: 1700000020000 },
      ],
      magicLink,
      emailSent: false,
    });

    const { container, unmount } = mountComponent(
      h(WorkspaceMembersModal, {
        workspace: TEAM_WORKSPACE,
        currentWorkspaceId: TEAM_WORKSPACE.id,
        onClose: vi.fn(),
      })
    );
    unmountFn = unmount;
    await waitNextTick(20);

    const emailInput = container.querySelector('.invite-email-input') as HTMLInputElement;
    const form = container.querySelector('form.ws-invite-card') as HTMLFormElement;
    inputText(emailInput, inviteeEmail);
    await waitNextTick();
    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await waitNextTick(30);

    const card = container.querySelector('[data-testid="ws-magic-link-card"]') as HTMLElement | null;
    expect(card).not.toBeNull();
    expect(card!.getAttribute('data-email-sent')).toBe('false');
    expect(card!.classList.contains('ws-magic-link-card--warning')).toBe(true);

    const notice = card!.querySelector('.ws-magic-link-card__notice[role="alert"]');
    expect(notice).not.toBeNull();
    expect(notice!.textContent).toContain('郵件外送服務尚未設定或寄送失敗，請直接複製下方 Magic Link 手動傳送給受邀者。');
    expect(toastMessage.value?.text).toBe('邀請已建立，但郵件未寄出，請直接複製 Magic Link 提供給受邀者。');
  });

  it('TC-WS-INVITE-03: 郵件寄送成功時顯示成功卡片樣式、無 role="alert" 區塊且 Toast 顯示寄送成功', async () => {
    const inviteeEmail = 'designer@example.com';
    const magicLink = 'https://nraft.do/#invite=tok-ok-03';
    const updatedMembers: WorkspaceMember[] = [
      ...BASE_MEMBERS,
      { email: inviteeEmail, name: 'designer', role: 'editor', joinedAt: 1700000030000 },
    ];

    vi.spyOn(ApiService, 'inviteWorkspaceMember').mockResolvedValue({
      members: updatedMembers,
      magicLink,
      emailSent: true,
    });

    const { container, unmount } = mountComponent(
      h(WorkspaceMembersModal, {
        workspace: TEAM_WORKSPACE,
        currentWorkspaceId: TEAM_WORKSPACE.id,
        onClose: vi.fn(),
      })
    );
    unmountFn = unmount;
    await waitNextTick(20);

    const emailInput = container.querySelector('.invite-email-input') as HTMLInputElement;
    const form = container.querySelector('form.ws-invite-card') as HTMLFormElement;
    inputText(emailInput, inviteeEmail);
    await waitNextTick();

    form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await waitNextTick(30);

    const card = container.querySelector('[data-testid="ws-magic-link-card"]') as HTMLElement | null;
    expect(card).not.toBeNull();
    expect(card!.getAttribute('data-email-sent')).toBe('true');
    expect(card!.classList.contains('ws-magic-link-card--sent')).toBe(true);
    expect(card!.classList.contains('ws-magic-link-card--warning')).toBe(false);

    expect(card!.textContent).toContain('已寄出電子郵件邀請');
    expect(card!.textContent).not.toContain('邀請已建立，但邀請信未寄出');
    expect(card!.querySelector('[role="alert"]')).toBeNull();

    expect(toastMessage.value?.text).toBe(`邀請信件已成功寄送至 ${inviteeEmail}！`);

    const linkInput = card!.querySelector('.ws-magic-link-card__input') as HTMLInputElement | null;
    expect(linkInput?.value).toBe(magicLink);
  });
});
