import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { h } from 'preact';
import { CalendarView } from '../../src/components/Calendar/CalendarView';
import { LocalDocStore } from '../../src/services/idb';
import { workspaceMeta } from '../../src/state/docs';
import { activeView, toastMessage } from '../../src/state/ui';
import { token } from '../../src/state/auth';
import { createMockDocument, mountComponent } from '../test_helpers';
import type { DocSummary, Document } from '../../src/types';

async function flushUi() {
  await Promise.resolve();
  await vi.advanceTimersByTimeAsync(60);
  await Promise.resolve();
}

describe('CalendarView 跨月重疊格去重與取消選中互動回歸測試', () => {
  let unmountFn: (() => void) | null = null;

  beforeEach(() => {
    vi.useFakeTimers();
    // 鎖定 2026-12-30（星期三）：2026-12 最後一週含 12/27–12/31 與 1/1–1/2，緊接 2027-01 第一週
    vi.setSystemTime(new Date(2026, 11, 30, 12, 0, 0));
    token.value = '';
    activeView.value = 'calendar';
    toastMessage.value = null;
    workspaceMeta.value = {
      workspaceId: 'ws-cal-dedup',
      folders: [],
      docMeta: {},
      settings: {},
    };
  });

  afterEach(() => {
    if (unmountFn) {
      unmountFn();
      unmountFn = null;
    }
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  const buildCrossMonthDocMeta = (): Record<string, DocSummary> => {
    const reminderTs = new Date(2026, 11, 30, 15, 30, 0).getTime();
    return {
      'daily-2026-12-30': {
        id: 'daily-2026-12-30',
        folderId: '',
        title: '2026-12-30更新',
        dailyDate: '2026-12-30',
        isTask: false,
        updatedAt: reminderTs,
      },
      'task-2026-12-30': {
        id: 'task-2026-12-30',
        folderId: '',
        title: '年底結算核對',
        isTask: true,
        taskStatus: 'todo',
        taskChecked: false,
        taskSchedule: '12月30日 星期三',
        taskScheduledIso: '2026-12-30',
        taskReminderAt: reminderTs,
        updatedAt: reminderTs,
      },
    };
  };

  // =========================================================================
  // 1. 跨月零重複渲染：2026-12 末週與 2027-01 首週交界完全去重
  // =========================================================================
  it('TC-CAL-DEDUP-01: 跨月相鄰月份已載入時，重複格渲染為純淨空白佔位格且日期／今日／晶片／選中框皆僅出現 1 份', async () => {
    vi.spyOn(LocalDocStore, 'getDoc').mockResolvedValue(undefined);
    const docMeta = buildCrossMonthDocMeta();
    workspaceMeta.value = {
      workspaceId: 'ws-cal-dedup',
      folders: [],
      docMeta,
      settings: {},
    };

    const { container, unmount } = mountComponent(
      h(CalendarView, {
        docMeta,
        onSelectDoc: vi.fn(),
        onNewDoc: vi.fn(),
      })
    );
    unmountFn = unmount;
    await flushUi();

    const decSection = container.querySelector('#month-banner-2026-12') as HTMLElement;
    const janSection = container.querySelector('#month-banner-2027-1') as HTMLElement;
    expect(decSection).not.toBeNull();
    expect(janSection).not.toBeNull();

    // 1. 2026-12-30 日期格全月曆恰好 1 個且位於 2026-12 區塊內（2027-01 區塊內零出現）
    const dec30Cells = container.querySelectorAll('.calendar-day-cell[data-date="2026-12-30"]');
    expect(dec30Cells.length).toBe(1);
    expect(decSection.contains(dec30Cells[0])).toBe(true);
    expect(janSection.querySelectorAll('[data-date="2026-12-30"]').length).toBe(0);

    // 2. 2027-01 第一列前 5 格（原 12/27–12/31）全為純淨靜態佔位格，無 data-date、日期數字與任何晶片
    const janFirstWeekCells = janSection
      .querySelectorAll('.nui-calendar-week-row')[0]
      .querySelectorAll('.calendar-day-cell');
    expect(janFirstWeekCells.length).toBe(7);
    for (let idx = 0; idx < 5; idx++) {
      const spacer = janFirstWeekCells[idx] as HTMLElement;
      expect(spacer.classList.contains('calendar-day-cell--overlap-spacer')).toBe(true);
      expect(spacer.getAttribute('aria-hidden')).toBe('true');
      expect(spacer.hasAttribute('data-date')).toBe(false);
      expect(spacer.textContent?.trim()).toBe('');
      expect(spacer.querySelector('.day-number')).toBeNull();
      expect(spacer.querySelector('.cal-daily-note-chip')).toBeNull();
      expect(spacer.querySelector('.cal-task-chip')).toBeNull();
      expect(spacer.querySelector('[data-testid="cal-event-chip"]')).toBeNull();
    }

    // 2026-12 最後一列尾端 2 格（原 1/1–1/2）也為靜態佔位格，1/1 與 1/2 僅在 2027-01 出現一次
    const decWeeks = decSection.querySelectorAll('.nui-calendar-week-row');
    const decLastWeekCells = decWeeks[decWeeks.length - 1].querySelectorAll('.calendar-day-cell');
    expect(decLastWeekCells[5].classList.contains('calendar-day-cell--overlap-spacer')).toBe(true);
    expect(decLastWeekCells[6].classList.contains('calendar-day-cell--overlap-spacer')).toBe(true);
    expect(container.querySelectorAll('[data-date="2027-01-01"]').length).toBe(1);
    expect(container.querySelectorAll('[data-date="2027-01-02"]').length).toBe(1);

    // 2026-12 第一列頂端前月未載入補白格（11/29、11/30）應保留正常 .day-number
    const decFirstCell = decWeeks[0].querySelectorAll('.calendar-day-cell')[0] as HTMLElement;
    expect(decFirstCell.classList.contains('calendar-day-cell--overlap-spacer')).toBe(false);
    expect(decFirstCell.querySelector('.day-number')?.textContent?.trim()).toBe('29');

    // 3. 今日藍圓點、每日筆記晶片、任務晶片與活動晶片皆恰好只有 1 個
    expect(container.querySelectorAll('.calendar-day-cell--today').length).toBe(1);
    const dailyChips = container.querySelectorAll('.cal-daily-note-chip');
    expect(dailyChips.length).toBe(1);
    expect(dailyChips[0].textContent).toContain('2026-12-30更新');
    expect(container.querySelectorAll('.cal-task-chip').length).toBe(1);
    expect(container.querySelectorAll('[data-testid="cal-event-chip"]').length).toBe(1);

    // 4. 點擊 2026-12-31 後，選中藍框、快捷雙按鈕與浮動日期卡片都恰好只有 1 個，且不出現於 2027-01
    const dec31Cells = container.querySelectorAll('[data-date="2026-12-31"]');
    expect(dec31Cells.length).toBe(1);
    (dec31Cells[0] as HTMLElement).click();
    await flushUi();

    const selectedCells = container.querySelectorAll('.calendar-day-cell--selected');
    const quickActionBars = container.querySelectorAll('.calendar-day-cell__quick-actions');
    const floatingPills = container.querySelectorAll('[data-testid="calendar-floating-date-pill"]');
    expect(selectedCells.length).toBe(1);
    expect(quickActionBars.length).toBe(1);
    expect(floatingPills.length).toBe(1);
    expect(decSection.contains(selectedCells[0])).toBe(true);
    expect(janSection.querySelector('.calendar-day-cell--selected')).toBeNull();
    expect(janSection.querySelector('.calendar-day-cell__quick-actions')).toBeNull();
    expect(janSection.querySelector('[data-testid="calendar-floating-date-pill"]')).toBeNull();
  });

  // =========================================================================
  // 2. 四種取消選中互動路徑（再點同一格／點空白佔位格／點月份橫幅／按 Escape）
  // =========================================================================
  it('TC-CAL-DESELECT-02: 支援再點同一格、點空白佔位格、點月份橫幅與按 Escape 徹底取消選中', async () => {
    vi.spyOn(LocalDocStore, 'getDoc').mockResolvedValue(undefined);
    const { container, unmount } = mountComponent(
      h(CalendarView, {
        docMeta: {},
        onSelectDoc: vi.fn(),
        onNewDoc: vi.fn(),
      })
    );
    unmountFn = unmount;
    await flushUi();

    const expectSelectedCount = (expected: number) => {
      expect(container.querySelectorAll('.calendar-day-cell--selected').length).toBe(expected);
      expect(container.querySelectorAll('[data-testid="calendar-floating-date-pill"]').length).toBe(expected);
      expect(container.querySelectorAll('.calendar-day-cell__quick-actions').length).toBe(expected);
    };

    const selectDec31 = async () => {
      const dec31 = container.querySelector('[data-date="2026-12-31"]') as HTMLElement;
      expect(dec31).not.toBeNull();
      dec31.click();
      await flushUi();
      expectSelectedCount(1);
    };

    // 路徑 A：點擊 2026-12-31 選中後，再次點擊同一格 → 全部歸 0
    await selectDec31();
    (container.querySelector('[data-date="2026-12-31"]') as HTMLElement).click();
    await flushUi();
    expectSelectedCount(0);

    // 路徑 B：重新選中後，點擊 .calendar-day-cell--overlap-spacer（空白佔位格）→ 全部歸 0
    await selectDec31();
    const spacer = container.querySelector('.calendar-day-cell--overlap-spacer') as HTMLElement;
    expect(spacer).not.toBeNull();
    spacer.click();
    await flushUi();
    expectSelectedCount(0);

    // 路徑 C：重新選中後，點擊 .nui-calendar-month-banner（月份橫幅）→ 全部歸 0
    await selectDec31();
    const monthBanner = container.querySelector('.nui-calendar-month-banner') as HTMLElement;
    expect(monthBanner).not.toBeNull();
    monthBanner.click();
    await flushUi();
    expectSelectedCount(0);

    // 路徑 D：重新選中後，按下 Escape 鍵 → 全部歸 0
    await selectDec31();
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await flushUi();
    expectSelectedCount(0);
  });

  // =========================================================================
  // 3. 取消選中後點頂部 + 快速新增任務，安全回退今日（2026-12-30 / 星期三）
  // =========================================================================
  it('TC-CAL-DESELECT-FALLBACK-03: 取消選中後點擊頂部 + 快速新增任務不崩潰，且排程安全回退今日 (星期三 / 2026-12-30)', async () => {
    vi.spyOn(LocalDocStore, 'getDoc').mockResolvedValue(undefined);
    vi.spyOn(LocalDocStore, 'putDoc').mockResolvedValue(undefined);
    const createdDoc = createMockDocument({ id: 'task-fallback-today', title: '跨年收尾檢查' });
    const onQuickCreateDoc = vi.fn().mockResolvedValue(createdDoc);
    const onSaveDoc = vi.fn().mockResolvedValue(undefined);

    const { container, unmount } = mountComponent(
      h(CalendarView, {
        docMeta: {},
        onSelectDoc: vi.fn(),
        onNewDoc: vi.fn(),
        onSaveDoc,
        onQuickCreateDoc,
      })
    );
    unmountFn = unmount;
    await flushUi();

    // 先選中 2026-12-31（星期四），再取消選中
    const dec31 = container.querySelector('[data-date="2026-12-31"]') as HTMLElement;
    dec31.click();
    await flushUi();
    expect(container.querySelectorAll('.calendar-day-cell--selected').length).toBe(1);

    dec31.click();
    await flushUi();
    expect(container.querySelectorAll('.calendar-day-cell--selected').length).toBe(0);

    // 點擊頂部 + 開啟快速新增任務彈窗
    const addBtn = container.querySelector('.nui-calendar-add-circle-btn') as HTMLButtonElement;
    expect(addBtn).not.toBeNull();
    addBtn.click();
    await flushUi();

    const modalOverlay = container.querySelector('[data-testid="new-task-modal-overlay"]');
    expect(modalOverlay).not.toBeNull();

    // 排程按鈕安全回退顯示今日（2026-12-30 為星期三），而非先前已取消的星期四
    const scheduleTag = container.querySelector('.tag-btn--active-schedule');
    expect(scheduleTag?.textContent).toContain('星期三');

    // 實際送出快速任務，驗證寫入標準 ISO 為 2026-12-30（絕不為空字串或 null）
    const input = container.querySelector('.popover-text-input') as HTMLInputElement;
    input.value = '跨年收尾檢查';
    input.dispatchEvent(new Event('input', { bubbles: true }));
    await flushUi();

    const submitBtn = container.querySelector('[data-testid="new-task-submit-btn"]') as HTMLButtonElement;
    submitBtn.click();
    await flushUi();

    expect(onQuickCreateDoc).toHaveBeenCalledWith('跨年收尾檢查');
    expect(onSaveDoc).toHaveBeenCalledTimes(1);
    const savedDoc = onSaveDoc.mock.calls[0][0] as Document;
    expect(savedDoc.taskScheduledIso).toBe('2026-12-30');
    expect(savedDoc.taskSchedule).toBe('12月30日 星期三');
    expect(savedDoc.blocks[0].meta?.scheduledIso).toBe('2026-12-30');
  });
});
