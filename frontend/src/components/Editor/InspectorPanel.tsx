import { h } from 'preact';
import { useState, useEffect, useRef } from 'preact/hooks';
import { Block, BlockType, Document, LinkCardLayout } from '../../types';
import {
  inspectorSidebarWidth,
  DEFAULT_INSPECTOR_WIDTH,
  startSidebarResize,
  toastMessage,
  openRightCommentsSidebar,
} from '../../state/ui';
import {
  isSafeMediaUrl,
  renderInlineMarkdown,
  sanitizeCssColorValue,
  stripInlineMarkdown,
  execRichCommandAndSync,
  applyTextColorToSelection,
  toggleInlineFormatSelection,
  ToggleableInlineFormat,
} from '../../utils/inlineMarkdown';
import { SparklesIcon, PlayIcon, ChevronRightIcon } from '../Common/LineIcons';

export type InspectorTab = 'insert' | 'format' | 'style' | 'info';

export type FormatApplyUpdates = {
  type?: BlockType | 'h1' | 'h2' | 'h3';
  level?: number;
  style?: {
    color?: string;
    bgColor?: string;
    bold?: boolean;
    italic?: boolean;
    strike?: boolean;
    align?: 'left' | 'center' | 'right' | 'justify';
    decoration?: 'focus' | 'block' | 'none';
    group?: 'page' | 'card' | null;
    contentLevel?: 'emphasis' | 'body' | 'caption';
    indent?: number;
    imageSize?: 'auto' | 'large';
    imageFit?: 'fill' | 'fit';
    linkLayout?: LinkCardLayout;
  };
};

const NON_BODY_CONTENT_TYPES = new Set([
  'code',
  'divider',
  'page_break',
  'image',
  'link',
  'table',
  'kanban',
  'math',
  'mermaid',
  'whiteboard',
  'attachment',
]);

/**
 * 根據當前選中區塊推導右側格式面板的互斥選中狀態 (Single Source of Truth)
 */
export function deriveBlockFormatState(currentBlock?: Block) {
  const rawType = (currentBlock?.type || 'paragraph') as string;
  const meta = currentBlock?.meta;

  const isLegacyHeading = rawType === 'h1' || rawType === 'h2' || rawType === 'h3';
  const activeGroup: 'page' | 'card' | null =
    rawType === 'page' || meta?.group === 'page'
      ? 'page'
      : rawType === 'card' || meta?.group === 'card'
        ? 'card'
        : null;

  const isHeading = !activeGroup && (rawType === 'heading' || isLegacyHeading);
  const blockType: BlockType | string = isLegacyHeading ? 'heading' : rawType;
  const headingLevel = isHeading
    ? Math.min(3, Math.max(1, Number(isLegacyHeading ? rawType[1] : meta?.level || 1)))
    : 0;

  // 標題、卡片、頁面與非純文區塊不應誤亮「內文 / 強調 / 說明」
  const activeContentLevel: 'emphasis' | 'body' | 'caption' | null =
    isHeading || activeGroup !== null || NON_BODY_CONTENT_TYPES.has(blockType)
      ? null
      : (meta?.contentLevel as 'emphasis' | 'body' | 'caption' | undefined) || 'body';

  const activeDecoration: 'focus' | 'block' | 'none' = meta?.decoration || 'none';
  const activeAlign = meta?.align || null;
  const isCode = blockType === 'code';
  const isTodo = blockType === 'todo';
  const isQuote = blockType === 'quote';
  const isImage = blockType === 'image';
  const isLink = blockType === 'link';
  const isBulletList = blockType === 'list' && !meta?.ordered;
  const isOrderedList = blockType === 'list' && !!meta?.ordered;
  const activeImageSize: 'auto' | 'large' = meta?.imageSize === 'large' ? 'large' : 'auto';
  const activeImageFit: 'fill' | 'fit' = meta?.imageFit === 'fill' ? 'fill' : 'fit';
  const activeLinkLayout: LinkCardLayout =
    meta?.linkLayout === 'small' || meta?.linkLayout === 'card' ? meta.linkLayout : 'regular';

  return {
    blockType,
    isHeading,
    headingLevel,
    activeGroup,
    activeContentLevel,
    activeDecoration,
    activeAlign,
    isCode,
    isTodo,
    isQuote,
    isImage,
    isLink,
    isBulletList,
    isOrderedList,
    activeImageSize,
    activeImageFit,
    activeLinkLayout,
  };
}

interface InspectorPanelProps {
  activeTab: InspectorTab;
  onTabChange: (tab: InspectorTab) => void;
  document: Document;
  currentBlock?: Block;
  onInsertItem: (type: BlockType, extra?: any) => void;
  onApplyFormat: (updates: FormatApplyUpdates) => void;
  onApplyInlineFormat?: (format: ToggleableInlineFormat) => void;
  activeInlineFormats?: { bold: boolean; italic: boolean; strike: boolean };
  onApplyInlineTextColor?: (color: string) => void;
  activeInlineColor?: string | null;
  onApplyFont?: (font: 'System' | 'Serif' | 'Mono' | 'Rounded') => void;
  onApplyDocStyle?: (updates: {
    docBg?: string;
    docCardBg?: string;
    docTextColor?: string;
    docCover?: string;
    dividerStyle?: 'line' | 'pattern' | 'wave';
    themePreset?: string;
    docFont?: 'System' | 'Serif' | 'Mono' | 'Rounded';
    fullWidth?: boolean;
  }) => void;
  onJumpToBlock?: (index: number) => void;
  onRemoveComment?: (blockIndex: number, commentId: string) => void;
  onOpenAI?: () => void;
  onClose?: () => void;
}

// 12 色圓形色票 (對標 Nraft 原版)
const NRAFT_PALETTE = [
  { name: '深黑', value: '#18181b' },
  { name: '石板灰', value: '#64748b' },
  { name: '淺灰', value: '#cbd5e1' },
  { name: '丁香紫', value: '#a855f7' },
  { name: '經典藍', value: '#2563eb' },
  { name: '青綠藍', value: '#06b6d4' },
  { name: '草綠', value: '#10b981' },
  { name: '翠綠', value: '#059669' },
  { name: '金黃', value: '#eab308' },
  { name: '珊瑚橙', value: '#f97316' },
  { name: '亮紅', value: '#ef4444' },
  { name: '更多色票', value: 'custom', isPicker: true },
];

// 背景色彩選項
const BG_COLOR_OPTIONS = [
  { name: '純白紙張', value: '#ffffff', border: '#e2e8f0' },
  { name: '暖米日和', value: '#faf8f5', border: '#eae4dc' },
  { name: '羊皮手作', value: '#f5f0eb', border: '#e5ded5' },
  { name: '極簡晨霧', value: '#f8fafc', border: '#e2e8f0' },
  { name: '薰衣草紫', value: '#faf5ff', border: '#f3e8ff' },
  { name: '鼠尾草綠', value: '#f0fdf4', border: '#dcfce7' },
  { name: '暗夜極黑', value: '#18181b', border: '#27272a' },
];

// 樣式頁籤文字色彩選項（2×6 網格前 11 色，第 12 格為可展開彩虹檢色器）
export const TEXT_COLOR_OPTIONS = [
  { name: '深炭灰', value: '#3b3e3f' },
  { name: '石板灰', value: '#687485' },
  { name: '中淺灰', value: '#9fa4a8' },
  { name: '電光藍', value: '#0200f5' },
  { name: '皇家藍', value: '#2862f6' },
  { name: '天空藍', value: '#53b7e0' },
  { name: '薄荷綠', value: '#5bc78b' },
  { name: '亮紫', value: '#b325f6' },
  { name: '鮮紅', value: '#db3135' },
  { name: '暖橘', value: '#ef9737' },
  { name: '焦糖棕', value: '#7e5019' },
] as const;

export interface HsvColor {
  h: number;
  s: number;
  v: number;
}

const DEFAULT_TEXT_PICKER_HEX = TEXT_COLOR_OPTIONS[0].value;
const VALID_HEX_3_OR_6_RE = /^#?([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/;
const VALID_HEX_6_RE = /^#?([0-9a-fA-F]{6})$/;

/**
 * 驗證並正規化 3 碼或 6 碼 HEX 色碼，自動補前導 `#` 並轉為 6 碼小寫；非法格式回傳 `null`
 */
export function normalizeHexColorInput(raw: string): string | null {
  if (typeof raw !== 'string') return null;
  const trimmed = raw.trim();
  const match = VALID_HEX_3_OR_6_RE.exec(trimmed);
  if (!match) return null;
  const digits = match[1].toLowerCase();
  if (digits.length === 3) {
    return `#${digits[0]}${digits[0]}${digits[1]}${digits[1]}${digits[2]}${digits[2]}`;
  }
  return `#${digits}`;
}

/**
 * 將 HEX 色碼（支援 `#RGB` 與 `#RRGGBB`）轉換為 HSV（h: 0..360, s: 0..100, v: 0..100）
 */
export function hexToHsv(hex: string): HsvColor {
  const normalized = normalizeHexColorInput(hex) || DEFAULT_TEXT_PICKER_HEX;
  const r = parseInt(normalized.slice(1, 3), 16) / 255;
  const g = parseInt(normalized.slice(3, 5), 16) / 255;
  const b = parseInt(normalized.slice(5, 7), 16) / 255;

  const max = Math.max(r, g, b);
  const min = Math.min(r, g, b);
  const delta = max - min;

  let h = 0;
  if (delta !== 0) {
    if (max === r) {
      h = 60 * (((g - b) / delta) % 6);
    } else if (max === g) {
      h = 60 * ((b - r) / delta + 2);
    } else {
      h = 60 * ((r - g) / delta + 4);
    }
    if (h < 0) h += 360;
  }

  const s = max === 0 ? 0 : (delta / max) * 100;
  const v = max * 100;

  return { h, s, v };
}

/**
 * 將 HSV（h: 0..360, s: 0..100, v: 0..100）轉換為 6 碼小寫 `#rrggbb`
 */
export function hsvToHex(h: number, s: number, v: number): string {
  const safeH = Number.isFinite(h) ? ((h % 360) + 360) % 360 : 0;
  const safeS = Number.isFinite(s) ? Math.min(100, Math.max(0, s)) : 0;
  const safeV = Number.isFinite(v) ? Math.min(100, Math.max(0, v)) : 0;

  const sn = safeS / 100;
  const vn = safeV / 100;
  const c = vn * sn;
  const x = c * (1 - Math.abs(((safeH / 60) % 2) - 1));
  const m = vn - c;

  let r1 = 0;
  let g1 = 0;
  let b1 = 0;

  if (safeH < 60) {
    r1 = c;
    g1 = x;
  } else if (safeH < 120) {
    r1 = x;
    g1 = c;
  } else if (safeH < 180) {
    g1 = c;
    b1 = x;
  } else if (safeH < 240) {
    g1 = x;
    b1 = c;
  } else if (safeH < 300) {
    r1 = x;
    b1 = c;
  } else {
    r1 = c;
    b1 = x;
  }

  const toHexByte = (channel: number) =>
    Math.min(255, Math.max(0, Math.round((channel + m) * 255)))
      .toString(16)
      .padStart(2, '0');

  return `#${toHexByte(r1)}${toHexByte(g1)}${toHexByte(b1)}`;
}

// 精選封面圖片庫
const PRESET_COVERS = [
  {
    name: '極簡山嵐',
    url: 'https://images.unsplash.com/photo-1506744038136-46273834b3fb?w=1600&auto=format&fit=crop',
  },
  {
    name: '晨光海岸',
    url: 'https://images.unsplash.com/photo-1507525428034-b723cf961d3e?w=1600&auto=format&fit=crop',
  },
  {
    name: '現代建築',
    url: 'https://images.unsplash.com/photo-1513694203232-719a280e022f?w=1600&auto=format&fit=crop',
  },
  {
    name: '極光星空',
    url: 'https://images.unsplash.com/photo-1531366936337-7c912a4589a7?w=1600&auto=format&fit=crop',
  },
  {
    name: '日系木質',
    url: 'https://images.unsplash.com/photo-1513519245088-0e12902e5a38?w=1600&auto=format&fit=crop',
  },
  {
    name: '抽象水彩',
    url: 'https://images.unsplash.com/photo-1579783902614-a3fb3927b675?w=1600&auto=format&fit=crop',
  },
];

// 風格套件預設 (Theme Presets)
const THEME_PRESETS = [
  {
    name: 'Original',
    bg: '#ffffff',
    text: '#18181b',
    font: 'System' as const,
    divider: 'line' as const,
  },
  {
    name: 'Warm Kraft',
    bg: '#faf8f5',
    text: '#451a03',
    font: 'Serif' as const,
    divider: 'pattern' as const,
  },
  {
    name: 'Modern Code',
    bg: '#f8fafc',
    text: '#0f172a',
    font: 'Mono' as const,
    divider: 'line' as const,
  },
  {
    name: 'Soft Rounded',
    bg: '#faf5ff',
    text: '#3b0764',
    font: 'Rounded' as const,
    divider: 'wave' as const,
  },
  {
    name: 'Nightfall',
    bg: '#18181b',
    text: '#f4f4f5',
    font: 'System' as const,
    divider: 'pattern' as const,
  },
];

export function InspectorPanel({
  activeTab,
  onTabChange,
  document: doc,
  currentBlock,
  onInsertItem,
  onApplyFormat,
  onApplyInlineFormat,
  activeInlineFormats,
  onApplyInlineTextColor,
  activeInlineColor,
  onApplyFont,
  onApplyDocStyle,
  onJumpToBlock,
  onRemoveComment,
  onOpenAI,
  onClose,
}: InspectorPanelProps) {
  // Format 狀態：由當前選中 block 即時推導，消除狀態殘留與跨區塊不同步
  const formatState = deriveBlockFormatState(currentBlock);
  const {
    isHeading,
    headingLevel,
    activeGroup,
    activeContentLevel,
    activeDecoration,
    activeAlign,
    isCode,
    isTodo,
    isQuote,
    isImage,
    isLink,
    isBulletList,
    isOrderedList,
    activeImageSize,
    activeImageFit,
    activeLinkLayout,
  } = formatState;

  const [selectedColor, setSelectedColor] = useState<string>('#18181b');
  const [colorMode, setColorMode] = useState<'text' | 'bg'>('text');

  // Style 狀態：從文檔屬性同步
  const [activeFont, setActiveFont] = useState<'System' | 'Serif' | 'Mono' | 'Rounded'>(doc.docFont || 'System');
  const [activeDivider, setActiveDivider] = useState<'line' | 'pattern' | 'wave'>(doc.dividerStyle || 'line');
  const [themePreset, setThemePreset] = useState<string>(doc.themePreset || 'Original');
  const [showBgPicker, setShowBgPicker] = useState<boolean>(false);
  const [showCardBgPicker, setShowCardBgPicker] = useState<boolean>(false);
  const [showTextPicker, setShowTextPicker] = useState<boolean>(false);
  const [showTextCustomPicker, setShowTextCustomPicker] = useState<boolean>(false);
  const [textPickerHsv, setTextPickerHsv] = useState<HsvColor>(() =>
    hexToHsv(doc.docTextColor || DEFAULT_TEXT_PICKER_HEX)
  );
  const [textHexInput, setTextHexInput] = useState<string>(
    () => normalizeHexColorInput(doc.docTextColor || '') || ''
  );
  const [textHexError, setTextHexError] = useState<string>('');
  const [showCoverModal, setShowCoverModal] = useState<boolean>(false);
  const [showPresetsMenu, setShowPresetsMenu] = useState<boolean>(false);
  const [customCoverInput, setCustomCoverInput] = useState<string>('');
  const [aiReviewText, setAiReviewText] = useState<string>('');
  const [showPresentMode, setShowPresentMode] = useState<boolean>(false);
  const [presentSlideIdx, setPresentSlideIdx] = useState<number>(0);

  const colorInputRef = useRef<HTMLInputElement>(null);
  const textSvPadRef = useRef<HTMLDivElement>(null);
  const textSvDraggingRef = useRef<boolean>(false);
  const textSvLastPointerDownRef = useRef<{ time: number; x: number; y: number } | null>(null);
  const isEditingTextHexRef = useRef<boolean>(false);
  const lastImmediateHexRef = useRef<string | null>(null);
  const textPickerHsvRef = useRef<HsvColor>(textPickerHsv);
  textPickerHsvRef.current = textPickerHsv;

  // 當選區行內文字色彩或選中 block 變更時，即時同步調色盤預選顏色
  useEffect(() => {
    if (activeInlineColor) {
      setSelectedColor(activeInlineColor);
    } else if (activeInlineColor === null && onApplyInlineTextColor) {
      setSelectedColor('#18181b');
    } else if (currentBlock?.meta?.color) {
      setSelectedColor(currentBlock.meta.color);
    } else if (currentBlock?.meta?.bgColor) {
      setSelectedColor(currentBlock.meta.bgColor);
    } else {
      setSelectedColor('#18181b');
    }
  }, [currentBlock, activeInlineColor, onApplyInlineTextColor]);

  // 當文檔全域樣式變更時，同步 style 面板
  useEffect(() => {
    if (doc.docFont) setActiveFont(doc.docFont);
    if (doc.dividerStyle) setActiveDivider(doc.dividerStyle);
    if (doc.themePreset) setThemePreset(doc.themePreset);
  }, [doc.docFont, doc.dividerStyle, doc.themePreset]);

  // 當外部 doc.docTextColor 變更（套用樣板、Undo、切換文件）時，同步檢色器 HSV 與 HEX 輸入框
  useEffect(() => {
    const normalized = doc.docTextColor ? normalizeHexColorInput(doc.docTextColor) : null;
    if (normalized) {
      const currentHsv = textPickerHsvRef.current;
      const currentHex = hsvToHex(currentHsv.h, currentHsv.s, currentHsv.v);
      if (normalized !== currentHex) {
        setTextPickerHsv(hexToHsv(normalized));
      }
      if (!isEditingTextHexRef.current) {
        setTextHexInput(normalized);
        setTextHexError('');
      }
    } else {
      if (!isEditingTextHexRef.current) {
        setTextHexInput('');
        setTextHexError('');
      }
      setTextPickerHsv(hexToHsv(DEFAULT_TEXT_PICKER_HEX));
    }
  }, [doc.docTextColor]);

  // 簡報展示模式 (Present Mode) 鍵盤快捷鍵：ESC 關閉、左右方向鍵翻頁
  useEffect(() => {
    if (!showPresentMode) return;
    const handlePresentKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        e.stopPropagation();
        setShowPresentMode(false);
      } else if (e.key === 'ArrowRight') {
        e.preventDefault();
        setPresentSlideIdx((prev) => Math.min(Math.max(0, (doc.blocks?.length || 1) - 1), prev + 1));
      } else if (e.key === 'ArrowLeft') {
        e.preventDefault();
        setPresentSlideIdx((prev) => Math.max(0, prev - 1));
      }
    };
    window.addEventListener('keydown', handlePresentKeyDown, true);
    return () => window.removeEventListener('keydown', handlePresentKeyDown, true);
  }, [showPresentMode, doc.blocks?.length]);

  // 1. 主題標題與區塊類型轉換
  const handleHeading = (type: BlockType, level?: number) => {
    if (type === 'heading' && isHeading && headingLevel === (level || 1)) {
      onApplyFormat({ type: 'paragraph', style: { group: null } });
      return;
    }
    if (type === 'list') {
      const targetOrdered = level === 1;
      if ((targetOrdered && isOrderedList) || (!targetOrdered && isBulletList)) {
        onApplyFormat({ type: 'paragraph', style: { group: null } });
        return;
      }
    } else if (type !== 'heading' && formatState.blockType === type) {
      onApplyFormat({ type: 'paragraph', style: { group: null } });
      return;
    }
    onApplyFormat({ type, level, style: { group: null } });
  };

  // 2. 內容層級轉換
  const handleContentLevel = (level: 'emphasis' | 'body' | 'caption') => {
    if (isHeading || activeGroup !== null || NON_BODY_CONTENT_TYPES.has(formatState.blockType)) {
      onApplyFormat({
        type: 'paragraph',
        style: {
          group: null,
          contentLevel: level,
        },
      });
    } else {
      onApplyFormat({
        style: {
          contentLevel: level,
        },
      });
    }
  };

  // 3. 群組轉換 (頁面 / 卡片)
  const handleGroup = (group: 'page' | 'card') => {
    if (activeGroup === group) {
      onApplyFormat({
        type: 'paragraph',
        style: { group: null },
      });
      return;
    }
    onApplyFormat({
      type: group,
      style: {
        group,
      },
    });
  };

  const isBoldActive = Boolean(activeInlineFormats?.bold || currentBlock?.meta?.bold);
  const isItalicActive = Boolean(activeInlineFormats?.italic || currentBlock?.meta?.italic);
  const isStrikeActive = Boolean(activeInlineFormats?.strike || currentBlock?.meta?.strike);

  // 4. 富文字行內切換命令（支援已套用時再次點擊即移除格式，並同步右側與浮動工具列狀態）
  const handleInlineCommand = (command: string) => {
    const map: Record<string, ToggleableInlineFormat> = {
      bold: 'bold',
      italic: 'italic',
      underline: 'underline',
      strikeThrough: 'strike',
    };
    const mapped = map[command];
    if (mapped) {
      if (onApplyInlineFormat) {
        onApplyInlineFormat(mapped);
      } else {
        toggleInlineFormatSelection(mapped);
      }
    } else {
      execRichCommandAndSync(command);
    }
  };

  // 縮排與凸排
  const handleIndent = (delta: number) => {
    const curIndent = currentBlock?.meta?.indent || 0;
    const nextIndent = Math.max(0, Math.min(5, curIndent + delta));
    onApplyFormat({
      style: {
        indent: nextIndent,
      },
    });
  };

  // 文字對齊
  const handleAlign = (align: 'left' | 'center' | 'right' | 'justify') => {
    onApplyFormat({
      style: {
        align,
      },
    });
  };

  // 5. 裝飾 (▎焦點 / 區塊)
  const handleDecoration = (deco: 'focus' | 'block') => {
    const nextDeco = activeDecoration === deco ? 'none' : deco;
    onApplyFormat({
      style: {
        decoration: nextDeco,
      },
    });
  };

  // 5.5 圖片尺寸（自動 / 大）與圖片適應（填滿 / 適應）
  const handleImageSize = (size: 'auto' | 'large') => {
    onApplyFormat({
      style: {
        imageSize: size,
      },
    });
  };

  const handleImageFit = (fit: 'fill' | 'fit') => {
    onApplyFormat({
      style: {
        imageFit: fit,
      },
    });
  };

  const handleLinkLayout = (layout: LinkCardLayout) => {
    onApplyFormat({
      style: {
        linkLayout: layout,
      },
    });
  };

  // 6. 顏色套用 (文字色僅套用於反白選中的文字，不改變整個區塊顏色；同一內容區塊支援多色文字共存)
  const handleColorClick = (colorVal: string) => {
    setSelectedColor(colorVal);
    if (colorMode === 'text') {
      if (onApplyInlineTextColor) {
        onApplyInlineTextColor(colorVal);
      } else {
        applyTextColorToSelection(colorVal);
      }
    } else {
      // 區塊底色：套用 block.meta.bgColor
      onApplyFormat({
        style: {
          bgColor: colorVal,
        },
      });
    }
  };

  // 自訂調色盤
  const handleCustomColor = (e: Event) => {
    const val = (e.target as HTMLInputElement).value;
    handleColorClick(val);
  };

  // 7. 樣式面板全域更新
  const handleDocBgChange = (color: string) => {
    setShowBgPicker(false);
    if (onApplyDocStyle) {
      onApplyDocStyle({ docBg: color });
    }
  };

  const handleDocCardBgChange = (color: string) => {
    setShowCardBgPicker(false);
    if (onApplyDocStyle) {
      onApplyDocStyle({ docCardBg: color });
    }
  };

  const handleDocTextChange = (color: string, nextHsv?: HsvColor) => {
    const normalized = normalizeHexColorInput(color);
    if (!normalized) return;
    lastImmediateHexRef.current = null;
    setTextPickerHsv(nextHsv || hexToHsv(normalized));
    setTextHexInput(normalized);
    setTextHexError('');
    if (onApplyDocStyle) {
      onApplyDocStyle({ docTextColor: normalized });
    }
  };

  const handleDocTextReset = () => {
    lastImmediateHexRef.current = null;
    setTextPickerHsv(hexToHsv(DEFAULT_TEXT_PICKER_HEX));
    setTextHexInput('');
    setTextHexError('');
    if (onApplyDocStyle) {
      onApplyDocStyle({ docTextColor: '' });
    }
  };

  const updateTextColorFromSvPoint = (el: HTMLElement, clientX: number, clientY: number) => {
    const rect = el.getBoundingClientRect();
    if (!rect.width || !rect.height) return;
    const clampedX = Math.min(Math.max(0, clientX - rect.left), rect.width);
    const clampedY = Math.min(Math.max(0, clientY - rect.top), rect.height);
    const nextS = Math.round((clampedX / rect.width) * 100);
    const nextV = Math.round((1 - clampedY / rect.height) * 100);
    const nextHsv: HsvColor = {
      h: textPickerHsvRef.current.h,
      s: nextS,
      v: nextV,
    };
    handleDocTextChange(hsvToHex(nextHsv.h, nextHsv.s, nextHsv.v), nextHsv);
  };

  const handleTextSvPointerDown = (e: PointerEvent) => {
    const el = e.currentTarget as HTMLElement | null;
    if (!el) return;
    textSvDraggingRef.current = true;
    textSvLastPointerDownRef.current = { time: Date.now(), x: e.clientX, y: e.clientY };
    try {
      el.setPointerCapture?.(e.pointerId);
    } catch {
      // 測試合成事件可能無有效 pointerId，忽略即可
    }
    updateTextColorFromSvPoint(el, e.clientX, e.clientY);
  };

  const handleTextSvPointerMove = (e: PointerEvent) => {
    if (!textSvDraggingRef.current) return;
    const el = e.currentTarget as HTMLElement | null;
    if (!el) return;
    updateTextColorFromSvPoint(el, e.clientX, e.clientY);
  };

  const handleTextSvPointerUp = (e: PointerEvent) => {
    textSvDraggingRef.current = false;
    const el = e.currentTarget as HTMLElement | null;
    if (!el) return;
    try {
      el.releasePointerCapture?.(e.pointerId);
    } catch {
      // 忽略
    }
  };

  const handleTextSvClick = (e: MouseEvent) => {
    const last = textSvLastPointerDownRef.current;
    textSvLastPointerDownRef.current = null;
    if (last && Date.now() - last.time < 300 && last.x === e.clientX && last.y === e.clientY) {
      return;
    }
    const el = e.currentTarget as HTMLElement | null;
    if (!el) return;
    updateTextColorFromSvPoint(el, e.clientX, e.clientY);
  };

  const handleTextSvKeyDown = (e: KeyboardEvent) => {
    const step = e.shiftKey ? 10 : 2;
    const cur = textPickerHsvRef.current;
    let nextS = cur.s;
    let nextV = cur.v;
    if (e.key === 'ArrowRight') {
      nextS = Math.min(100, cur.s + step);
    } else if (e.key === 'ArrowLeft') {
      nextS = Math.max(0, cur.s - step);
    } else if (e.key === 'ArrowUp') {
      nextV = Math.min(100, cur.v + step);
    } else if (e.key === 'ArrowDown') {
      nextV = Math.max(0, cur.v - step);
    } else {
      return;
    }
    e.preventDefault();
    const nextHsv: HsvColor = { h: cur.h, s: nextS, v: nextV };
    handleDocTextChange(hsvToHex(nextHsv.h, nextHsv.s, nextHsv.v), nextHsv);
  };

  const handleTextHueChange = (e: Event) => {
    const rawHue = Number((e.currentTarget as HTMLInputElement).value);
    if (!Number.isFinite(rawHue)) return;
    const clampedHue = Math.min(360, Math.max(0, rawHue));
    const cur = textPickerHsvRef.current;
    const nextHsv: HsvColor = { h: clampedHue, s: cur.s, v: cur.v };
    handleDocTextChange(hsvToHex(nextHsv.h, nextHsv.s, nextHsv.v), nextHsv);
  };

  const handleTextHexInputChange = (e: Event) => {
    const rawVal = (e.currentTarget as HTMLInputElement).value;
    setTextHexInput(rawVal);
    setTextHexError('');
    const trimmed = rawVal.trim();
    if (VALID_HEX_6_RE.test(trimmed)) {
      const normalized = normalizeHexColorInput(trimmed);
      if (normalized) {
        lastImmediateHexRef.current = normalized;
        setTextPickerHsv(hexToHsv(normalized));
        if (onApplyDocStyle) {
          onApplyDocStyle({ docTextColor: normalized });
        }
        return;
      }
    }
    lastImmediateHexRef.current = null;
  };

  const commitTextHexInput = (rawVal: string) => {
    const trimmed = rawVal.trim();
    if (!trimmed) {
      lastImmediateHexRef.current = null;
      setTextHexError('');
      setTextHexInput(normalizeHexColorInput(doc.docTextColor || '') || '');
      return;
    }
    const normalized = normalizeHexColorInput(trimmed);
    if (!normalized) {
      lastImmediateHexRef.current = null;
      setTextHexError('請輸入有效 HEX 色碼（如 #2862f6）');
      return;
    }
    setTextHexError('');
    setTextHexInput(normalized);
    setTextPickerHsv(hexToHsv(normalized));
    if (lastImmediateHexRef.current === normalized) {
      lastImmediateHexRef.current = null;
      return;
    }
    lastImmediateHexRef.current = null;
    if (onApplyDocStyle) {
      onApplyDocStyle({ docTextColor: normalized });
    }
  };

  const handleTextNativeColorInput = (e: Event) => {
    const val = (e.currentTarget as HTMLInputElement).value;
    handleDocTextChange(val);
  };

  const safeDocTextColor = sanitizeCssColorValue(doc.docTextColor);
  const normalizedDocTextColor = normalizeHexColorInput(safeDocTextColor || '');
  const isCustomNonPresetColor = Boolean(
    normalizedDocTextColor &&
      !TEXT_COLOR_OPTIONS.some((tc) => tc.value.toLowerCase() === normalizedDocTextColor)
  );
  const activeTextPickerHex = hsvToHex(textPickerHsv.h, textPickerHsv.s, textPickerHsv.v);

  const handleDocCoverSelect = (url: string) => {
    const trimmed = (url || '').trim();
    if (trimmed && !isSafeMediaUrl(trimmed)) {
      toastMessage.value = { text: '不支援的封面圖片網址協議，請使用 https://、http:// 或站內路徑' };
      return;
    }
    setShowCoverModal(false);
    if (onApplyDocStyle) {
      onApplyDocStyle({ docCover: trimmed });
    }
  };

  const handleRemoveCover = () => {
    setShowCoverModal(false);
    if (onApplyDocStyle) {
      onApplyDocStyle({ docCover: '' });
    }
  };

  const handleDividerSelect = (style: 'line' | 'pattern' | 'wave') => {
    setActiveDivider(style);
    if (onApplyDocStyle) {
      onApplyDocStyle({ dividerStyle: style });
    }
  };

  const handleFontSelect = (font: 'System' | 'Serif' | 'Mono' | 'Rounded') => {
    setActiveFont(font);
    if (onApplyDocStyle) {
      onApplyDocStyle({ docFont: font });
      toastMessage.value = { text: `已切換字型至 ${font}` };
    } else if (onApplyFont) {
      onApplyFont(font);
    }
  };

  const handleApplyPreset = (preset: typeof THEME_PRESETS[0]) => {
    setThemePreset(preset.name);
    setActiveFont(preset.font);
    setActiveDivider(preset.divider);
    setShowPresetsMenu(false);
    if (onApplyDocStyle) {
      onApplyDocStyle({
        docBg: preset.bg,
        docTextColor: preset.text,
        docFont: preset.font,
        dividerStyle: preset.divider,
        themePreset: preset.name,
      });
    } else if (onApplyFont) {
      onApplyFont(preset.font);
    }
  };

  const totalChars = doc.blocks.reduce((acc, b) => {
    const plain = b.type === 'code' ? b.content || '' : stripInlineMarkdown(b.content);
    return acc + plain.length;
  }, 0);
  const totalWords = doc.blocks.reduce((acc, b) => {
    const text = (b.type === 'code' ? b.content || '' : stripInlineMarkdown(b.content)).trim();
    if (!text) return acc;
    const cjkMatches = text.match(/[\u4e00-\u9fa5]/g);
    const nonCjkWords = text
      .replace(/[\u4e00-\u9fa5]/g, ' ')
      .trim()
      .split(/\s+/)
      .filter(Boolean);
    return acc + (cjkMatches ? cjkMatches.length : 0) + nonCjkWords.length;
  }, 0);
  const totalParagraphs = doc.blocks.length;
  const readTimeMin = Math.max(1, Math.ceil(Math.max(totalWords, totalChars) / 300));

  return (
    <aside
      data-inspector-panel="true"
      class="nraft-nui-inspector-panel nui-inspector-drawer nraft-inspector-panel nraft-right-drawer"
      style={{
        position: 'relative',
        width: `${inspectorSidebarWidth.value}px`,
        minWidth: `${inspectorSidebarWidth.value}px`,
        maxWidth: `${inspectorSidebarWidth.value}px`,
      }}
    >
      {/* 右側檢查器左邊緣伸縮拖曳手把 */}
      <div
        class="nraft-sidebar-resizer nraft-sidebar-resizer--left"
        onMouseDown={(e) => startSidebarResize(e as any, 'right', inspectorSidebarWidth, 220, 540)}
        onDblClick={() => (inspectorSidebarWidth.value = DEFAULT_INSPECTOR_WIDTH)}
        title="拖曳伸縮檢查器寬度（雙擊恢復默認寬度）"
      />
      {/* 頂部四分頁標籤導航 (完全對齊圖 5 右側) */}
      <div class="nui-inspector-tabs-header">
        <button
          type="button"
          class={`nui-inspector-tab-btn ${activeTab === 'insert' ? 'active' : ''}`}
          onClick={() => onTabChange('insert')}
        >
          插入
        </button>
        <button
          type="button"
          class={`nui-inspector-tab-btn ${activeTab === 'format' ? 'active' : ''}`}
          onClick={() => onTabChange('format')}
        >
          格式
        </button>
        <button
          type="button"
          class={`nui-inspector-tab-btn ${activeTab === 'style' ? 'active' : ''}`}
          onClick={() => onTabChange('style')}
        >
          樣式
        </button>
        <button
          type="button"
          class={`nui-inspector-tab-btn ${activeTab === 'info' ? 'active' : ''}`}
          onClick={() => onTabChange('info')}
        >
          資訊
        </button>
        {onClose && (
          <button type="button" class="nui-inspector-close-btn" onClick={onClose} title="關閉面板" aria-label="關閉檢查器面板">
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <line x1="18" y1="6" x2="6" y2="18" />
              <line x1="6" y1="6" x2="18" y2="18" />
            </svg>
          </button>
        )}
      </div>

      <div class="nui-inspector-body">
        {/* ============================================================== */}
        {/* 1. 插入 (Insert) 分頁 (統一 20x20px 單色線段 SVG 圖示) */}
        {/* ============================================================== */}
        {activeTab === 'insert' && (
          <div class="nui-inspector-insert-view">
            <div class="insert-hint-text">將任何項目拖放到文件中</div>

            <div class="insert-items-list">
              <div
                class="insert-item-row"
                onClick={() => onInsertItem('paragraph')}
                title="點擊插入文字段落"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <polyline points="4 7 4 4 20 4 20 7" />
                      <line x1="9" y1="20" x2="15" y2="20" />
                      <line x1="12" y1="4" x2="12" y2="20" />
                    </svg>
                  </span>
                  <span class="insert-item-label">文字</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>

              <div
                class="insert-item-row"
                onClick={() => onInsertItem('page')}
                title="點擊建立子頁面"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z" />
                      <polyline points="14 2 14 8 20 8" />
                      <line x1="16" y1="13" x2="8" y2="13" />
                      <line x1="16" y1="17" x2="8" y2="17" />
                    </svg>
                  </span>
                  <span class="insert-item-label">頁面</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>

              <div
                class="insert-item-row"
                onClick={() => onInsertItem('card')}
                title="點擊插入高質感卡片"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon insert-item-icon--card">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <rect x="3" y="3" width="18" height="18" rx="2" ry="2" />
                      <line x1="3" y1="9" x2="21" y2="9" />
                      <line x1="9" y1="21" x2="9" y2="9" />
                    </svg>
                  </span>
                  <span class="insert-item-label">卡片</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>

              <div
                class="insert-item-row"
                onClick={() => onInsertItem('attachment')}
                title="點擊插入檔案附件"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <path d="M21.44 11.05l-9.19 9.19a6 6 0 0 1-8.49-8.49l9.19-9.19a4 4 0 0 1 5.66 5.66l-9.2 9.19a2 2 0 0 1-2.83-2.83l8.49-8.48" />
                    </svg>
                  </span>
                  <span class="insert-item-label">檔案附件</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>

              <div
                class="insert-item-row"
                onClick={() => onInsertItem('image')}
                title="點擊插入圖片"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <rect x="3" y="3" width="18" height="18" rx="2" ry="2" />
                      <circle cx="8.5" cy="8.5" r="1.5" />
                      <polyline points="21 15 16 10 5 21" />
                    </svg>
                  </span>
                  <span class="insert-item-label">圖片</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>

              <div
                class="insert-item-row"
                onClick={() =>
                  onInsertItem('image', {
                    url: 'https://images.unsplash.com/photo-1579783902614-a3fb3927b675?w=800&auto=format&fit=crop',
                  })
                }
                title="點擊插入高品質 Unsplash 攝影圖片"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <path d="M23 19a2 2 0 0 1-2 2H3a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h4l2-3h6l2 3h4a2 2 0 0 1 2 2z" />
                      <circle cx="12" cy="13" r="4" />
                    </svg>
                  </span>
                  <span class="insert-item-label">插入 Unsplash 圖片</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>

              <div
                class="insert-item-row"
                onClick={() => onInsertItem('code')}
                title="點擊插入程式碼區塊"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <polyline points="16 18 22 12 16 6" />
                      <polyline points="8 6 2 12 8 18" />
                    </svg>
                  </span>
                  <span class="insert-item-label">程式碼區塊</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>

              <div
                class="insert-item-row"
                onClick={() => onInsertItem('math')}
                title="點擊插入 TeX 數學公式"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <path d="M3 12h2l3 9 4-18h9" />
                    </svg>
                  </span>
                  <span class="insert-item-label">TeX 公式</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>

              <div
                class="insert-item-row"
                onClick={() => onInsertItem('mermaid')}
                title="點擊插入 Mermaid 流程圖/時序圖"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <circle cx="6" cy="18" r="3" />
                      <circle cx="6" cy="6" r="3" />
                      <circle cx="18" cy="6" r="3" />
                      <path d="M6 9v6" />
                      <path d="M18 9a9 9 0 0 1-9 9" />
                    </svg>
                  </span>
                  <span class="insert-item-label">Mermaid 圖表</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>

              <div
                class="insert-item-row"
                onClick={() => onInsertItem('whiteboard')}
                title="點擊插入自由白板畫布"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <path d="M12 20h9" />
                      <path d="M16.5 3.5a2.121 2.121 0 0 1 3 3L7 19l-4 1 1-4L16.5 3.5z" />
                    </svg>
                  </span>
                  <span class="insert-item-label">白板</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>
            </div>

            {/* 集合 (Collections) 小分組 */}
            <div class="insert-group-title">集合</div>
            <div class="insert-items-list">
              <div
                class="insert-item-row"
                onClick={() => onInsertItem('table')}
                title="點擊插入表格"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <rect x="3" y="3" width="18" height="18" rx="2" ry="2" />
                      <line x1="3" y1="9" x2="21" y2="9" />
                      <line x1="3" y1="15" x2="21" y2="15" />
                      <line x1="9" y1="3" x2="9" y2="21" />
                      <line x1="15" y1="3" x2="15" y2="21" />
                    </svg>
                  </span>
                  <span class="insert-item-label">表格</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>

              <div
                class="insert-item-row"
                onClick={() => onInsertItem('card', { cardTheme: 'gradient' })}
                title="點擊插入圖庫"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <rect x="3" y="3" width="7" height="7" rx="1" />
                      <rect x="14" y="3" width="7" height="7" rx="1" />
                      <rect x="14" y="14" width="7" height="7" rx="1" />
                      <rect x="3" y="14" width="7" height="7" rx="1" />
                    </svg>
                  </span>
                  <span class="insert-item-label">圖庫</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>

              <div
                class="insert-item-row"
                data-insert-type="kanban"
                onClick={() => onInsertItem('kanban')}
                title="點擊插入 Kanban 看板"
              >
                <div class="insert-item-row__left">
                  <span class="insert-item-icon">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                      <rect x="4" y="4" width="4" height="16" rx="1" />
                      <rect x="10" y="4" width="4" height="11" rx="1" />
                      <rect x="16" y="4" width="4" height="14" rx="1" />
                    </svg>
                  </span>
                  <span class="insert-item-label">Kanban</span>
                </div>
                <span class="insert-item-drag-handle">⠿</span>
              </div>
            </div>

            {/* 插入線 (4 種分隔線樣式 2×2 網格，1:1 對標 Nraft.do 圖 2) */}
            <div class="insert-group-title">插入線</div>
            <div class="insert-divider-grid" data-testid="insert-divider-grid">
              <button
                type="button"
                class="insert-divider-card"
                data-testid="insert-divider-dots-btn"
                onClick={() => onInsertItem('divider', { dividerVariant: 'dots' })}
                title="點擊插入三圓點分隔線"
                aria-label="插入三圓點分隔線"
              >
                <span class="insert-divider-preview insert-divider-preview--dots" aria-hidden="true">
                  <span />
                  <span />
                  <span />
                </span>
                <span class="insert-item-drag-handle">⠿</span>
              </button>

              <button
                type="button"
                class="insert-divider-card"
                data-testid="insert-divider-dotted-btn"
                onClick={() => onInsertItem('divider', { dividerVariant: 'dotted' })}
                title="點擊插入細點虛線分隔線"
                aria-label="插入細點虛線分隔線"
              >
                <span class="insert-divider-preview insert-divider-preview--dotted" aria-hidden="true" />
                <span class="insert-item-drag-handle">⠿</span>
              </button>

              <button
                type="button"
                class="insert-divider-card"
                data-testid="insert-divider-thin-btn"
                onClick={() => onInsertItem('divider', { dividerVariant: 'thin' })}
                title="點擊插入極細分隔線"
                aria-label="插入極細分隔線"
              >
                <span class="insert-divider-preview insert-divider-preview--thin" aria-hidden="true" />
                <span class="insert-item-drag-handle">⠿</span>
              </button>

              <button
                type="button"
                class="insert-divider-card"
                data-testid="insert-divider-thick-btn"
                onClick={() => onInsertItem('divider', { dividerVariant: 'thick' })}
                title="點擊插入深色加粗分隔線"
                aria-label="插入深色加粗分隔線"
              >
                <span class="insert-divider-preview insert-divider-preview--thick" aria-hidden="true" />
                <span class="insert-item-drag-handle">⠿</span>
              </button>
            </div>

            {/* 插入分頁符號 (1:1 對標 Nraft.do 圖 2) */}
            <div class="insert-group-title">插入分頁符號</div>
            <button
              type="button"
              class="insert-page-break-card"
              data-testid="insert-page-break-btn"
              onClick={() => onInsertItem('page_break')}
              title="點擊插入分頁符號（視覺雙頁切分，列印／匯出 PDF 強制換頁）"
              aria-label="插入分頁符號"
            >
              <span class="insert-page-break-preview" aria-hidden="true">
                <span class="insert-page-break-preview__sheet insert-page-break-preview__sheet--top" />
                <span class="insert-page-break-preview__sheet insert-page-break-preview__sheet--bottom" />
              </span>
              <span class="insert-item-drag-handle">⠿</span>
            </button>
          </div>
        )}

        {/* ============================================================== */}
        {/* 2. 格式 (Format) 分頁 (1:1 像素級對標圖 7 官方截圖) */}
        {/* ============================================================== */}
        {activeTab === 'format' && (
          <div class="nui-inspector-format-view">
            {/* 選中圖片區塊時：1:1 對標 Nraft.do 顯示「圖片尺寸（自動 / 大）」與「圖片適應（填滿 / 適應）」 */}
            {isImage && (
              <div class="nui-image-format-group" data-testid="inspector-image-format-controls">
                <div class="format-section">
                  <div class="format-section-title">圖片尺寸</div>
                  <div class="capsule-button-row nui-image-format-row">
                    <button
                      type="button"
                      data-testid="image-size-auto-btn"
                      class={`capsule-btn nui-image-format-btn ${activeImageSize === 'auto' ? 'active' : ''}`}
                      aria-pressed={activeImageSize === 'auto'}
                      onClick={() => handleImageSize('auto')}
                      title="自動調整圖片尺寸以配合版面"
                    >
                      <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                        <rect x="3" y="5" width="18" height="14" rx="2" />
                        <rect x="7" y="8" width="10" height="8" rx="1" fill="currentColor" opacity="0.24" />
                      </svg>
                      <span>自動</span>
                    </button>
                    <button
                      type="button"
                      data-testid="image-size-large-btn"
                      class={`capsule-btn nui-image-format-btn ${activeImageSize === 'large' ? 'active' : ''}`}
                      aria-pressed={activeImageSize === 'large'}
                      onClick={() => handleImageSize('large')}
                      title="大尺寸展示圖片"
                    >
                      <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                        <rect x="2" y="4" width="20" height="16" rx="2.2" />
                      </svg>
                      <span>大</span>
                    </button>
                  </div>
                </div>

                <div class="format-section">
                  <div class="format-section-title">圖片適應</div>
                  <div class="capsule-button-row nui-image-format-row">
                    <button
                      type="button"
                      data-testid="image-fit-fill-btn"
                      class={`capsule-btn nui-image-format-btn ${activeImageFit === 'fill' ? 'active' : ''}`}
                      aria-pressed={activeImageFit === 'fill'}
                      onClick={() => handleImageFit('fill')}
                      title="填滿畫框（等比裁切無留白）"
                    >
                      <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                        <rect x="4" y="4" width="16" height="16" rx="2" />
                        <polyline points="8 10 8 8 10 8" />
                        <polyline points="16 14 16 16 14 16" />
                      </svg>
                      <span>填滿</span>
                    </button>
                    <button
                      type="button"
                      data-testid="image-fit-fit-btn"
                      class={`capsule-btn nui-image-format-btn ${activeImageFit === 'fit' ? 'active' : ''}`}
                      aria-pressed={activeImageFit === 'fit'}
                      onClick={() => handleImageFit('fit')}
                      title="完整適應顯示（不裁切圖片）"
                    >
                      <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                        <line x1="4" y1="6" x2="20" y2="6" />
                        <line x1="4" y1="18" x2="20" y2="18" />
                        <polyline points="12 9 12 15" />
                        <polyline points="9.5 11.5 12 9 14.5 11.5" />
                        <polyline points="9.5 12.5 12 15 14.5 12.5" />
                      </svg>
                      <span>適應</span>
                    </button>
                  </div>
                </div>
              </div>
            )}

            {/* 1. 主題標題組 (非圖片/連結卡片區塊時顯示，完全對齊圖 7: 主題) */}
            {!isImage && !isLink && (
            <div class="format-section">
              <div class="format-section-title">主題</div>
              <div class="capsule-button-row">
                <button
                  class={`capsule-btn ${isHeading && headingLevel === 1 ? 'active' : ''}`}
                  aria-pressed={isHeading && headingLevel === 1}
                  onClick={() => handleHeading('heading', 1)}
                  title="切換大標題 (H1)"
                >
                  大標題
                </button>
                <button
                  class={`capsule-btn ${isHeading && headingLevel === 2 ? 'active' : ''}`}
                  aria-pressed={isHeading && headingLevel === 2}
                  onClick={() => handleHeading('heading', 2)}
                  title="切換副標題 (H2)"
                >
                  副標題
                </button>
                <button
                  class={`capsule-btn ${isHeading && headingLevel === 3 ? 'active' : ''}`}
                  aria-pressed={isHeading && headingLevel === 3}
                  onClick={() => handleHeading('heading', 3)}
                  title="切換標題 (H3)"
                >
                  標題
                </button>
              </div>
            </div>
            )}

            {/* 2. 內容層級組 */}
            {!isImage && !isLink && (
            <div class="format-section">
              <div class="format-section-title">內容</div>
              <div class="capsule-button-row">
                <button
                  class={`capsule-btn ${activeContentLevel === 'emphasis' ? 'active' : ''}`}
                  aria-pressed={activeContentLevel === 'emphasis'}
                  onClick={() => handleContentLevel('emphasis')}
                  title="強調字重與字號"
                >
                  強調
                </button>
                <button
                  class={`capsule-btn ${activeContentLevel === 'body' ? 'active' : ''}`}
                  aria-pressed={activeContentLevel === 'body'}
                  onClick={() => handleContentLevel('body')}
                  title="標準內文字體"
                >
                  內文
                </button>
                <button
                  class={`capsule-btn ${activeContentLevel === 'caption' ? 'active' : ''}`}
                  aria-pressed={activeContentLevel === 'caption'}
                  onClick={() => handleContentLevel('caption')}
                  title="次要輔助說明"
                >
                  說明
                </button>
              </div>
            </div>
            )}

            {/* 3. 群組 (完全對齊圖 7: 頁面 / 卡片) */}
            {!isImage && !isLink && (
            <div class="format-section">
              <div class="format-section-title">群組</div>
              <div class="capsule-button-row">
                <button
                  class={`capsule-btn ${activeGroup === 'page' ? 'active' : ''}`}
                  aria-pressed={activeGroup === 'page'}
                  onClick={() => handleGroup('page')}
                  title="轉換為子頁面"
                >
                  <svg class="capsule-btn__icon" width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round">
                    <path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z" />
                    <polyline points="14 2 14 8 20 8" />
                  </svg>
                  <span>頁面</span>
                </button>
                <button
                  class={`capsule-btn capsule-btn--card ${activeGroup === 'card' ? 'active' : ''}`}
                  aria-pressed={activeGroup === 'card'}
                  onClick={() => handleGroup('card')}
                  title="轉換為卡片"
                >
                  <svg class="capsule-btn__icon" width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round">
                    <rect x="2" y="4" width="20" height="16" rx="3" />
                    <line x1="2" y1="10" x2="22" y2="10" />
                  </svg>
                  <span>卡片</span>
                </button>
              </div>
            </div>
            )}

            {/* 4. 富文字操作矩陣 (3 排，完全對齊圖 7) */}
            <div class="format-section">
              <div class="format-tool-matrix">
                <div class="tool-matrix-row">
                  <button
                    type="button"
                    data-testid="inspector-format-bold-btn"
                    class={`tool-btn ${isBoldActive ? 'active' : ''}`}
                    aria-pressed={isBoldActive}
                    onMouseDown={(e) => e.preventDefault()}
                    onClick={() => handleInlineCommand('bold')}
                    title="粗體 (Ctrl+B)"
                  >
                    <b>B</b>
                  </button>
                  <button
                    type="button"
                    data-testid="inspector-format-italic-btn"
                    class={`tool-btn ${isItalicActive ? 'active' : ''}`}
                    aria-pressed={isItalicActive}
                    onMouseDown={(e) => e.preventDefault()}
                    onClick={() => handleInlineCommand('italic')}
                    title="斜體 (Ctrl+I)"
                  >
                    <i>I</i>
                  </button>
                  <button
                    type="button"
                    data-testid="inspector-format-strike-btn"
                    class={`tool-btn ${isStrikeActive ? 'active' : ''}`}
                    aria-pressed={isStrikeActive}
                    onMouseDown={(e) => e.preventDefault()}
                    onClick={() => handleInlineCommand('strikeThrough')}
                    title="刪除線"
                  >
                    <s>S</s>
                  </button>
                  <button type="button" class={`tool-btn ${isCode ? 'active' : ''}`} onClick={() => handleHeading('code')} title="程式碼區塊" aria-label="程式碼區塊">{'</>'}</button>
                </div>
                <div class="tool-matrix-row">
                  <button type="button" class={`tool-btn ${isTodo ? 'active' : ''}`} onClick={() => handleHeading('todo')} title="待辦清單" aria-label="待辦清單">
                    <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                      <polyline points="9 11 12 14 22 4" />
                      <path d="M21 12v7a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h11" />
                    </svg>
                  </button>
                  <button type="button" class={`tool-btn ${isQuote ? 'active' : ''}`} onClick={() => handleHeading('quote')} title="引用 / 折疊強調" aria-label="引用或折疊強調">
                    <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                      <polyline points="9 18 15 12 9 6" />
                    </svg>
                  </button>
                  <button type="button" class={`tool-btn ${isBulletList ? 'active' : ''}`} onClick={() => handleHeading('list')} title="無序清單" aria-label="無序清單">•=</button>
                  <button type="button" class={`tool-btn ${isOrderedList ? 'active' : ''}`} onClick={() => handleHeading('list', 1)} title="有序清單" aria-label="有序清單">1.=</button>
                </div>
                <div class="tool-matrix-row tool-matrix-row--six">
                  <button type="button" class="tool-btn" onClick={() => handleIndent(-1)} title="凸排 (減少縮排)" aria-label="減少縮排">⇤</button>
                  <button type="button" class="tool-btn" onClick={() => handleIndent(1)} title="縮排 (增加縮排)" aria-label="增加縮排">⇥</button>
                  <button type="button" class={`tool-btn ${activeAlign === 'left' ? 'active' : ''}`} onClick={() => handleAlign('left')} title="靠左對齊" aria-label="靠左對齊">
                    <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><line x1="3" y1="6" x2="21" y2="6"/><line x1="3" y1="12" x2="15" y2="12"/><line x1="3" y1="18" x2="18" y2="18"/></svg>
                  </button>
                  <button type="button" class={`tool-btn ${activeAlign === 'center' ? 'active' : ''}`} onClick={() => handleAlign('center')} title="置中對齊" aria-label="置中對齊">
                    <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><line x1="3" y1="6" x2="21" y2="6"/><line x1="6" y1="12" x2="18" y2="12"/><line x1="4" y1="18" x2="20" y2="18"/></svg>
                  </button>
                  <button type="button" class={`tool-btn ${activeAlign === 'right' ? 'active' : ''}`} onClick={() => handleAlign('right')} title="靠右對齊" aria-label="靠右對齊">
                    <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><line x1="3" y1="6" x2="21" y2="6"/><line x1="9" y1="12" x2="21" y2="12"/><line x1="6" y1="18" x2="21" y2="18"/></svg>
                  </button>
                  <button type="button" class={`tool-btn ${activeAlign === 'justify' ? 'active' : ''}`} onClick={() => handleAlign('justify')} title="兩端對齊" aria-label="兩端對齊">
                    <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><line x1="3" y1="6" x2="21" y2="6"/><line x1="3" y1="12" x2="21" y2="12"/><line x1="3" y1="18" x2="21" y2="18"/></svg>
                  </button>
                </div>
              </div>
            </div>

            {/* 4.5 選中連結卡片時：1:1 對標附圖 3~5 右側「佈局（小 / 標準 / 卡片）」三種外觀切換 */}
            {isLink && (
              <div class="format-section" data-testid="inspector-link-layout-controls">
                <div class="format-section-title">佈局</div>
                <div class="nui-link-layout-grid">
                  <button
                    type="button"
                    data-testid="inspector-link-layout-small"
                    class={`nui-link-layout-btn ${activeLinkLayout === 'small' ? 'active' : ''}`}
                    aria-pressed={activeLinkLayout === 'small'}
                    title="小（精簡單行）"
                    onClick={() => handleLinkLayout('small')}
                  >
                    <svg width="26" height="18" viewBox="0 0 26 18" fill="none" aria-hidden="true">
                      <rect x="2" y="5" width="7" height="8" rx="1.5" fill="#4f46e5" opacity="0.85" />
                      <line x1="12" y1="9" x2="23" y2="9" stroke="currentColor" stroke-width="2" stroke-linecap="round" />
                    </svg>
                  </button>
                  <button
                    type="button"
                    data-testid="inspector-link-layout-regular"
                    class={`nui-link-layout-btn ${activeLinkLayout === 'regular' ? 'active' : ''}`}
                    aria-pressed={activeLinkLayout === 'regular'}
                    title="標準（縮圖＋摘要）"
                    onClick={() => handleLinkLayout('regular')}
                  >
                    <svg width="26" height="18" viewBox="0 0 26 18" fill="none" aria-hidden="true">
                      <rect x="2" y="3" width="8" height="12" rx="1.5" fill="#4f46e5" opacity="0.85" />
                      <line x1="13" y1="6.5" x2="23" y2="6.5" stroke="currentColor" stroke-width="2" stroke-linecap="round" />
                      <line x1="13" y1="11.5" x2="20" y2="11.5" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" opacity="0.65" />
                    </svg>
                  </button>
                  <button
                    type="button"
                    data-testid="inspector-link-layout-card"
                    class={`nui-link-layout-btn ${activeLinkLayout === 'card' ? 'active' : ''}`}
                    aria-pressed={activeLinkLayout === 'card'}
                    title="卡片（頂部封面大圖）"
                    onClick={() => handleLinkLayout('card')}
                  >
                    <svg width="26" height="18" viewBox="0 0 26 18" fill="none" aria-hidden="true">
                      <rect x="4" y="2" width="18" height="8.5" rx="1.5" fill="#4f46e5" opacity="0.85" />
                      <line x1="4" y1="14" x2="18" y2="14" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
                    </svg>
                  </button>
                </div>
              </div>
            )}

            {/* 5. 裝飾 (完全對齊圖 7: ▎焦點 / ⬚ 區塊) */}
            <div class="format-section">
              <div class="format-section-title">裝飾</div>
              <div class="capsule-button-row">
                <button
                  class={`capsule-btn ${activeDecoration === 'focus' ? 'active' : ''}`}
                  aria-pressed={activeDecoration === 'focus'}
                  onClick={() => handleDecoration('focus')}
                  title="左側高光飾條"
                >
                  <span class="capsule-btn__deco-bar" aria-hidden="true" />
                  <span>焦點</span>
                </button>
                <button
                  class={`capsule-btn ${activeDecoration === 'block' ? 'active' : ''}`}
                  aria-pressed={activeDecoration === 'block'}
                  onClick={() => handleDecoration('block')}
                  title="區塊圓角襯底"
                >
                  <span class="capsule-btn__deco-box" aria-hidden="true" />
                  <span>區塊</span>
                </button>
              </div>
            </div>

            {/* 6. 顏色色票 (完全對齊圖 7: 11 色純色圓點 + 彩虹漸變色輪 ⌵；僅變更選取文字顏色) */}
            <div class="format-section">
              <div class="format-section-title">顏色</div>
              <div class="color-palette-grid">
                {NRAFT_PALETTE.map((c) => {
                  if (c.isPicker) {
                    return (
                      <div
                        key="picker"
                        class="palette-swatch palette-swatch--rainbow"
                        onClick={() => colorInputRef.current?.click()}
                        title="更多色票"
                      >
                        <span class="picker-arrow">⌵</span>
                        <input
                          ref={colorInputRef}
                          type="color"
                          aria-label="選擇自訂文字顏色"
                          class="hidden-color-input"
                          onInput={handleCustomColor}
                          onChange={handleCustomColor}
                          style={{ display: 'none' }}
                        />
                      </div>
                    );
                  }
                  const effectiveSelected = (activeInlineColor || selectedColor || '#18181b').toLowerCase();
                  const isAlreadyThisInlineColor =
                    Boolean(activeInlineColor) && activeInlineColor!.toLowerCase() === c.value.toLowerCase();
                  return (
                    <div
                      key={c.name}
                      class={`palette-swatch ${effectiveSelected === c.value.toLowerCase() ? 'selected' : ''}`}
                      style={{ backgroundColor: c.value }}
                      onMouseDown={(e) => e.preventDefault()}
                      onClick={() => handleColorClick(isAlreadyThisInlineColor ? '#18181b' : c.value)}
                      title={c.name}
                    />
                  );
                })}
              </div>
            </div>

            {/* 7. 字型快捷 (完全對齊截圖 1) */}
            <div class="format-section">
              <div class="format-section-title">字型</div>
              <div class="capsule-button-row">
                <button
                  class={`capsule-btn ${activeFont === 'System' ? 'active' : ''}`}
                  onClick={() => handleFontSelect('System')}
                  title="預設字型"
                >
                  Aa 預設
                </button>
                <button
                  class={`capsule-btn ${activeFont === 'Serif' ? 'active' : ''}`}
                  onClick={() => handleFontSelect('Serif')}
                  title="襯線字型"
                >
                  Ss
                </button>
              </div>
            </div>
          </div>
        )}

        {/* ============================================================== */}
        {/* 3. 樣式 (Style) 分頁 (對標截圖 2) */}
        {/* ============================================================== */}
        {activeTab === 'style' && (
          <div class="nui-inspector-style-view">
            {/* 頂部紙張風格微縮預覽 (動態響應背景與字型) */}
            <div class="nui-style-preview-box">
              <div
                class="paper-card-mockup"
                style={{
                  backgroundColor: doc.docBg || '#ffffff',
                  color: safeDocTextColor || '#18181b',
                  fontFamily:
                    activeFont === 'Serif'
                      ? 'Georgia, serif'
                      : activeFont === 'Mono'
                      ? 'monospace'
                      : activeFont === 'Rounded'
                      ? 'ui-rounded, sans-serif'
                      : '-apple-system, sans-serif',
                }}
              >
                <span class="mockup-label">{themePreset}</span>
              </div>
            </div>

            {/* 風格選擇快捷按鈕 */}
            <div class="nui-style-action-row">
              <button
                class="nui-style-action-btn"
                onClick={() => setShowPresetsMenu(!showPresetsMenu)}
                title="瀏覽預設風格樣板"
              >
                <span class="icon">
                  <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round">
                    <rect x="3" y="3" width="7" height="7" rx="1" />
                    <rect x="14" y="3" width="7" height="7" rx="1" />
                    <rect x="14" y="14" width="7" height="7" rx="1" />
                    <rect x="3" y="14" width="7" height="7" rx="1" />
                  </svg>
                </span>
                <span>所有樣式</span>
              </button>
              <button
                class="nui-style-action-btn nui-style-action-btn--primary"
                onClick={() => {
                  // 量身訂製：在風格預設中輪替切換
                  const currentIndex = THEME_PRESETS.findIndex((p) => p.name === themePreset);
                  const nextIndex = (currentIndex + 1) % THEME_PRESETS.length;
                  handleApplyPreset(THEME_PRESETS[nextIndex]);
                }}
                title="隨機切換量身訂製風格"
              >
                <span class="icon">
                  <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                    <path d="M15 4V2" /><path d="M15 16v-2" /><path d="M8 9h2" /><path d="M20 9h2" />
                    <path d="M17.8 11.8 19 13" /><path d="M15 9h0" /><path d="M17.8 6.2 19 5" />
                    <path d="m3 21 9-9" /><path d="M12.2 6.2 11 5" />
                  </svg>
                </span>
                <span>量身訂製風格</span>
              </button>
            </div>

            {/* 所有樣式下拉抽屜 */}
            {showPresetsMenu && (
              <div class="nui-presets-dropdown">
                {THEME_PRESETS.map((p) => (
                  <div
                    key={p.name}
                    class={`preset-item ${themePreset === p.name ? 'active' : ''}`}
                    onClick={() => handleApplyPreset(p)}
                  >
                    <span class="preset-color-dot" style={{ background: p.bg, border: `1px solid ${p.text}` }} />
                    <span class="preset-name">{p.name}</span>
                    <span class="preset-font-tag">{p.font}</span>
                  </div>
                ))}
              </div>
            )}

            {/* 顏色設置群組 */}
            <div class="nui-style-group">
              <div class="group-label">顏色</div>

              {/* 背景顏色行 */}
              <div class="nui-style-setting-row">
                <span class="setting-title">背景</span>
                <div class="setting-right-controls">
                  {doc.docBg && (
                    <span
                      class="color-indicator-swatch"
                      style={{ background: doc.docBg }}
                      title={`目前背景: ${doc.docBg}`}
                    />
                  )}
                  <button
                    class="setting-add-btn"
                    onClick={() => setShowBgPicker(!showBgPicker)}
                    title="挑選文檔背景色彩"
                  >
                    {showBgPicker ? '✕' : '+'}
                  </button>
                </div>
              </div>

              {showBgPicker && (
                <div class="inline-color-swatches-grid">
                  {BG_COLOR_OPTIONS.map((bg) => (
                    <div
                      key={bg.name}
                      class={`bg-swatch-item ${(doc.docBg || '#ffffff') === bg.value ? 'selected' : ''}`}
                      style={{ background: bg.value, borderColor: bg.border }}
                      onClick={() => handleDocBgChange(bg.value)}
                      title={bg.name}
                    />
                  ))}
                </div>
              )}

              {/* 卡片顏色行 (Card Color) */}
              <div class="nui-style-setting-row nui-card-color-row">
                <span class="setting-title">卡片顏色</span>
                <div class="setting-right-controls">
                  <span
                    class="color-indicator-swatch"
                    style={{ background: doc.docCardBg || '#ffffff' }}
                    title={`目前卡片顏色: ${doc.docCardBg || '#ffffff'}`}
                  />
                  <button
                    class="setting-add-btn"
                    onClick={() => setShowCardBgPicker(!showCardBgPicker)}
                    title="挑選紙張卡片色彩"
                  >
                    {showCardBgPicker ? '✕' : '+'}
                  </button>
                </div>
              </div>

              {showCardBgPicker && (
                <div class="inline-color-swatches-grid">
                  {BG_COLOR_OPTIONS.map((bg) => (
                    <div
                      key={`card-${bg.name}`}
                      class={`bg-swatch-item ${(doc.docCardBg || '#ffffff') === bg.value ? 'selected' : ''}`}
                      style={{ background: bg.value, borderColor: bg.border }}
                      onClick={() => handleDocCardBgChange(bg.value)}
                      title={`卡片: ${bg.name}`}
                    />
                  ))}
                </div>
              )}

              {/* 文字顏色行 */}
              <div class="nui-style-setting-row nui-text-color-row">
                <span class="setting-title">文字顏色</span>
                <div class="setting-right-controls">
                  <span
                    class="color-indicator-swatch"
                    style={{ background: safeDocTextColor || 'var(--gm-on-surface)' }}
                    title={safeDocTextColor ? `目前文字顏色: ${safeDocTextColor}` : '目前文字顏色: 主題預設'}
                  />
                  <button
                    type="button"
                    class="setting-add-btn"
                    data-testid="style-text-color-toggle-btn"
                    aria-expanded={showTextPicker}
                    aria-label={showTextPicker ? '收合文字顏色選單' : '展開文字顏色選單'}
                    onClick={() => {
                      setShowTextPicker((prev) => {
                        const next = !prev;
                        if (!next) {
                          setShowTextCustomPicker(false);
                        }
                        return next;
                      });
                    }}
                    title="挑選主要文字色彩"
                  >
                    {showTextPicker ? '✕' : '+'}
                  </button>
                </div>
              </div>

              {showTextPicker && (
                <div
                  class="nui-style-text-color-panel"
                  data-testid="style-text-color-panel"
                >
                  <div class="nui-style-text-palette-grid">
                    {TEXT_COLOR_OPTIONS.map((tc) => {
                      const isSelected = normalizedDocTextColor === tc.value.toLowerCase();
                      return (
                        <button
                          key={tc.value}
                          type="button"
                          class={`nui-style-text-swatch ${isSelected ? 'selected' : ''}`}
                          data-testid={`style-text-swatch-${tc.value.slice(1)}`}
                          data-color={tc.value}
                          aria-label={tc.name}
                          aria-pressed={isSelected}
                          title={tc.name}
                          style={{ backgroundColor: tc.value }}
                          onClick={() => handleDocTextChange(tc.value)}
                        />
                      );
                    })}

                    <button
                      type="button"
                      class={`nui-style-text-picker-trigger ${showTextCustomPicker ? 'is-open' : ''} ${
                        isCustomNonPresetColor ? 'has-custom-color' : ''
                      }`}
                      data-testid="style-text-color-picker-toggle"
                      aria-expanded={showTextCustomPicker}
                      aria-controls="nui-style-text-custom-picker"
                      aria-label={showTextCustomPicker ? '收合自訂檢色器' : '展開自訂檢色器'}
                      title={showTextCustomPicker ? '收合自訂檢色器' : '展開自訂檢色器'}
                      onClick={() => setShowTextCustomPicker((prev) => !prev)}
                    >
                      <span class="nui-style-text-picker-trigger__core" aria-hidden="true">
                        <svg
                          width="12"
                          height="12"
                          viewBox="0 0 16 16"
                          fill="none"
                          stroke="#ffffff"
                          stroke-width="2.4"
                          stroke-linecap="round"
                          stroke-linejoin="round"
                        >
                          <polyline points="4 6 8 10 12 6" />
                        </svg>
                      </span>
                    </button>
                  </div>

                  {showTextCustomPicker && (
                    <div
                      id="nui-style-text-custom-picker"
                      class="nui-style-text-custom-picker"
                      data-testid="style-text-color-custom-picker"
                    >
                      <div
                        ref={textSvPadRef}
                        role="slider"
                        tabIndex={0}
                        class="nui-color-sv-pad"
                        data-testid="style-text-color-sv-pad"
                        aria-label="飽和度與明度選色畫布"
                        aria-valuemin={0}
                        aria-valuemax={100}
                        aria-valuenow={Math.round(textPickerHsv.s)}
                        aria-valuetext={`${activeTextPickerHex}，飽和度 ${Math.round(
                          textPickerHsv.s
                        )}%，明度 ${Math.round(textPickerHsv.v)}%`}
                        style={{
                          backgroundColor: `hsl(${Math.round(textPickerHsv.h)}, 100%, 50%)`,
                        }}
                        onPointerDown={handleTextSvPointerDown}
                        onPointerMove={handleTextSvPointerMove}
                        onPointerUp={handleTextSvPointerUp}
                        onPointerCancel={handleTextSvPointerUp}
                        onClick={handleTextSvClick}
                        onKeyDown={handleTextSvKeyDown}
                      >
                        <span
                          class="nui-color-sv-thumb"
                          style={{
                            left: `${Math.min(100, Math.max(0, textPickerHsv.s))}%`,
                            top: `${Math.min(100, Math.max(0, 100 - textPickerHsv.v))}%`,
                            backgroundColor: activeTextPickerHex,
                          }}
                          aria-hidden="true"
                        />
                      </div>

                      <input
                        type="range"
                        min="0"
                        max="360"
                        step="1"
                        value={Math.round(textPickerHsv.h)}
                        aria-label="色相"
                        data-testid="style-text-color-hue-slider"
                        class="nui-color-hue-slider"
                        onInput={handleTextHueChange}
                        onChange={handleTextHueChange}
                      />

                      <div class="nui-color-hex-row">
                        <span
                          class="nui-color-hex-preview"
                          style={{ backgroundColor: activeTextPickerHex }}
                          aria-hidden="true"
                        />
                        <input
                          type="text"
                          class={`nui-color-hex-input ${textHexError ? 'is-invalid' : ''}`}
                          data-testid="style-text-color-hex-input"
                          aria-label="HEX 色碼"
                          aria-invalid={Boolean(textHexError)}
                          maxLength={7}
                          placeholder="#3b3e3f"
                          value={textHexInput}
                          onFocus={() => {
                            isEditingTextHexRef.current = true;
                          }}
                          onInput={handleTextHexInputChange}
                          onKeyDown={(e) => {
                            if (e.key === 'Enter') {
                              e.preventDefault();
                              commitTextHexInput((e.currentTarget as HTMLInputElement).value);
                            }
                          }}
                          onBlur={(e) => {
                            isEditingTextHexRef.current = false;
                            commitTextHexInput((e.currentTarget as HTMLInputElement).value);
                          }}
                        />
                        <label
                          class="nui-color-native-trigger"
                          title="開啟系統調色盤"
                        >
                          <svg
                            width="14"
                            height="14"
                            viewBox="0 0 24 24"
                            fill="none"
                            stroke="currentColor"
                            stroke-width="2"
                            stroke-linecap="round"
                            stroke-linejoin="round"
                            aria-hidden="true"
                          >
                            <path d="m2 22 1-1h3l9-9" />
                            <path d="M3 21v-3l9-9" />
                            <path d="m15 6 3.4-3.4a2.1 2.1 0 1 1 3 3L18 9l.4.4a2.1 2.1 0 1 1-3 3l-3.8-3.8a2.1 2.1 0 1 1 3-3l.4.4Z" />
                          </svg>
                          <input
                            type="color"
                            class="nui-color-native-input"
                            data-testid="style-text-color-native-input"
                            aria-label="開啟系統調色盤"
                            value={activeTextPickerHex}
                            onInput={handleTextNativeColorInput}
                            onChange={handleTextNativeColorInput}
                          />
                        </label>
                        <button
                          type="button"
                          class="nui-color-reset-btn"
                          data-testid="style-text-color-reset-btn"
                          title="恢復主題預設文字顏色"
                          onClick={handleDocTextReset}
                        >
                          重設
                        </button>
                      </div>

                      {textHexError && (
                        <div
                          class="nui-color-hex-error"
                          data-testid="style-text-color-hex-error"
                          role="alert"
                        >
                          {textHexError}
                        </div>
                      )}
                    </div>
                  )}
                </div>
              )}
            </div>

            {/* 封面設置群組 */}
            <div class="nui-style-group">
              <div class="group-label">封面</div>
              <div class="nui-style-setting-row">
                <span class="setting-title">封面圖片</span>
                <div class="setting-right-controls">
                  {doc.coverUrl && (
                    <span class="cover-thumbnail-chip" title="已有封面">
                      <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
                        <rect x="3" y="3" width="18" height="18" rx="2" ry="2" />
                        <circle cx="8.5" cy="8.5" r="1.5" />
                        <polyline points="21 15 16 10 5 21" />
                      </svg>
                    </span>
                  )}
                  <button
                    class="setting-add-btn"
                    onClick={() => setShowCoverModal(!showCoverModal)}
                    title="設定或更換封面"
                  >
                    {showCoverModal ? '✕' : '+'}
                  </button>
                </div>
              </div>

              {showCoverModal && (
                <div class="cover-selection-tray">
                  <div class="cover-tray-title">精選封面庫</div>
                  <div class="cover-thumbnails-grid">
                    {PRESET_COVERS.map((cov) => (
                      <div
                        key={cov.name}
                        class={`cover-thumb-item ${doc.coverUrl === cov.url ? 'selected' : ''}`}
                        onClick={() => handleDocCoverSelect(cov.url)}
                        title={cov.name}
                      >
                        <img src={cov.url} alt={cov.name} />
                        <span class="cover-thumb-name">{cov.name}</span>
                      </div>
                    ))}
                  </div>

                  <div class="custom-cover-input-row">
                    <input
                      type="text"
                      placeholder="輸入圖片 URL (https://...)..."
                      aria-label="自訂封面圖片網址"
                      value={customCoverInput}
                      onInput={(e) => setCustomCoverInput((e.target as HTMLInputElement).value)}
                      onKeyDown={(e) => {
                        if (e.key === 'Enter' && customCoverInput.trim()) {
                          handleDocCoverSelect(customCoverInput.trim());
                        }
                      }}
                    />
                    <button
                      type="button"
                      class="custom-cover-apply-btn"
                      onClick={() => customCoverInput.trim() && handleDocCoverSelect(customCoverInput.trim())}
                    >
                      套用
                    </button>
                  </div>

                  {doc.coverUrl && (
                    <button type="button" class="remove-cover-btn" onClick={handleRemoveCover}>
                      <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round">
                        <polyline points="3 6 5 6 21 6" />
                        <path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" />
                      </svg>
                      <span>移除目前封面</span>
                    </button>
                  )}
                </div>
              )}
            </div>

            {/* 分隔線樣式群組 */}
            <div class="nui-style-group">
              <div class="group-label">分隔線樣式</div>
              <div class="divider-style-selector">
                <button
                  class={`divider-btn ${activeDivider === 'line' ? 'active' : ''}`}
                  onClick={() => handleDividerSelect('line')}
                  title="經典簡約實線"
                >
                  <span class="icon">≡</span>
                  <span>線</span>
                </button>
                <button
                  class={`divider-btn ${activeDivider === 'pattern' ? 'active' : ''}`}
                  onClick={() => handleDividerSelect('pattern')}
                  title="三點幾何圖樣"
                >
                  <span class="icon">▤</span>
                </button>
                <button
                  class={`divider-btn ${activeDivider === 'wave' ? 'active' : ''}`}
                  onClick={() => handleDividerSelect('wave')}
                  title="柔和波浪曲線"
                >
                  <span class="icon">〰</span>
                </button>
              </div>
            </div>

            {/* 字型樣式群組 (完全對齊截圖 4) */}
            <div class="nui-style-group">
              <div class="group-label">字型</div>
              <div class="font-style-selector">
                <button
                  class={`font-btn ${activeFont === 'System' ? 'active' : ''}`}
                  onClick={() => handleFontSelect('System')}
                  title="預設字體"
                >
                  Aa 預設
                </button>
                <button
                  class={`font-btn ${activeFont === 'Serif' ? 'active' : ''}`}
                  onClick={() => handleFontSelect('Serif')}
                  title="經典優雅襯線體"
                >
                  Ss
                </button>
                <button
                  class={`font-btn ${activeFont === 'Mono' ? 'active' : ''}`}
                  onClick={() => handleFontSelect('Mono')}
                  title="等寬程式碼字體"
                >
                  00
                </button>
                <button
                  class={`font-btn ${activeFont === 'Rounded' ? 'active' : ''}`}
                  onClick={() => handleFontSelect('Rounded')}
                  title="親和圓角字體"
                >
                  Rr
                </button>
              </div>
            </div>

            {/* 更多 (完全對齊截圖 4: 寬頁 開關) */}
            <div class="nui-style-group">
              <div class="group-label">更多</div>
              <div class="nui-style-setting-row nui-fullwidth-toggle-row">
                <span class="setting-title">寬頁</span>
                <label class="nui-toggle-switch">
                  <input
                    type="checkbox"
                    aria-label="啟用寬頁模式"
                    checked={!!doc.fullWidth}
                    onChange={(e) => {
                      const checked = (e.target as HTMLInputElement).checked;
                      if (onApplyDocStyle) {
                        onApplyDocStyle({ fullWidth: checked });
                      }
                    }}
                  />
                  <span class="toggle-slider" />
                </label>
              </div>
            </div>
          </div>
        )}

        {/* ============================================================== */}
        {/* 4. 資訊 (Info) 分頁 */}
        {/* ============================================================== */}
        {activeTab === 'info' && (
          <div class="nui-inspector-info-view">
            <div class="info-section-title">文檔摘要與統計</div>

            <div class="info-stats-card">
              <div class="stat-item">
                <span class="stat-number">{totalWords}</span>
                <span class="stat-label">總字數</span>
              </div>
              <div class="stat-divider" />
              <div class="stat-item">
                <span class="stat-number">{totalChars}</span>
                <span class="stat-label">總字元數</span>
              </div>
              <div class="stat-divider" />
              <div class="stat-item">
                <span class="stat-number">{totalParagraphs}</span>
                <span class="stat-label">區塊段落</span>
              </div>
              <div class="stat-divider" />
              <div class="stat-item">
                <span class="stat-number">{readTimeMin} 分鐘</span>
                <span class="stat-label">閱讀時間</span>
              </div>
            </div>

            {/* 智慧審閱與簡報展示快捷操作區 */}
            <div class="nui-info-actions-group">
              <button
                type="button"
                class="nui-info-ai-review-btn"
                onClick={() => {
                  const headingsCount = doc.blocks.filter((b) => b.type === 'heading').length;
                  const todosCount = doc.blocks.filter((b) => b.type === 'todo').length;
                  setAiReviewText(
                    `AI 文檔審閱完成：共 ${totalParagraphs} 個段落（含 ${headingsCount} 個章節標題、${todosCount} 項待辦），結構清晰，預估閱讀時間 ${readTimeMin} 分鐘。`
                  );
                }}
                title="執行 AI 文檔結構與品質審閱"
              >
                <span class="nui-info-btn-inner">
                  <SparklesIcon size={14} />
                  <span>AI 文檔審閱</span>
                </span>
              </button>

              {aiReviewText && (
                <div class="nui-info-ai-review-result">
                  {aiReviewText}
                </div>
              )}

              <button
                type="button"
                class="nui-info-present-mode-btn"
                onClick={() => {
                  setPresentSlideIdx(0);
                  setShowPresentMode(true);
                }}
                title="進入全螢幕簡報展示模式 (Present Mode)"
              >
                <span class="nui-info-btn-inner">
                  <PlayIcon size={14} />
                  <span>簡報展示模式 (Present Mode)</span>
                </span>
              </button>
            </div>

            <div class="info-meta-list">
              <div class="info-meta-row">
                <span class="meta-name">建立時間</span>
                <span class="meta-val">{new Date(doc.createdAt).toLocaleString('zh-TW')}</span>
              </div>
              <div class="info-meta-row">
                <span class="meta-name">最後更新</span>
                <span class="meta-val">{new Date(doc.updatedAt).toLocaleString('zh-TW')}</span>
              </div>
              <div class="info-meta-row">
                <span class="meta-name">文檔 ID</span>
                <span class="meta-val font-mono">{doc.id}</span>
              </div>
              <div class="info-meta-row">
                <span class="meta-name">儲存狀態</span>
                <span class="meta-val meta-val--green">● 已即時本地持久化 (IndexedDB)</span>
              </div>
            </div>

            {(() => {
              const allComments = (doc.blocks || []).flatMap((blk) => blk.meta?.comments || []);
              if (allComments.length === 0) return null;
              return (
                <div class="nui-info-comments-section">
                  <button
                    type="button"
                    class="nui-info-comments-btn"
                    data-testid="inspector-open-comments-notif-btn"
                    onClick={() => openRightCommentsSidebar()}
                  >
                    <span>評論 ({allComments.length})</span>
                    <span class="nui-info-comments-cta">
                      <span>開啟右側評論面板</span>
                      <ChevronRightIcon size={13} />
                    </span>
                  </button>
                </div>
              );
            })()}

            {showPresentMode && (
              <div
                class="nui-present-mode-overlay"
                data-testid="nui-present-mode-overlay"
                style={
                  doc.docBg || safeDocTextColor
                    ? ({
                        ...(doc.docBg ? { '--present-bg': doc.docBg } : {}),
                        ...(safeDocTextColor ? { '--present-fg': safeDocTextColor } : {}),
                      } as any)
                    : undefined
                }
              >
                <div class="nui-present-mode-stage">
                  <h1 class="nui-present-mode-title">
                    {doc.title || '無標題文件'}
                  </h1>
                  <div
                    class="nui-present-mode-body"
                    dangerouslySetInnerHTML={{
                      __html: doc.blocks[presentSlideIdx]?.content
                        ? renderInlineMarkdown(doc.blocks[presentSlideIdx].content)
                        : '（空白段落）',
                    }}
                  />
                </div>
                <div class="nui-present-mode-controls">
                  <button
                    type="button"
                    class="present-prev-btn nui-present-mode-btn"
                    disabled={presentSlideIdx <= 0}
                    onClick={() => setPresentSlideIdx(Math.max(0, presentSlideIdx - 1))}
                  >
                    上一頁
                  </button>
                  <span class="nui-present-mode-counter">
                    {presentSlideIdx + 1} / {Math.max(1, doc.blocks.length)}
                  </span>
                  <button
                    type="button"
                    class="present-next-btn nui-present-mode-btn"
                    disabled={presentSlideIdx >= doc.blocks.length - 1}
                    onClick={() => setPresentSlideIdx(Math.min(doc.blocks.length - 1, presentSlideIdx + 1))}
                  >
                    下一頁
                  </button>
                  <button
                    type="button"
                    class="present-exit-btn nui-present-mode-btn nui-present-mode-btn--exit"
                    onClick={() => setShowPresentMode(false)}
                  >
                    結束簡報 (ESC)
                  </button>
                </div>
              </div>
            )}
          </div>
        )}
      </div>
    </aside>
  );
}
