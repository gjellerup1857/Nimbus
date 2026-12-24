import { RefObject } from 'preact';
import { useEffect, useRef } from 'preact/hooks';

export type ClickOutsideTargetRef = RefObject<HTMLElement | null>;

/**
 * 偵測指定元素集合之外的點擊並觸發關閉回呼。
 * 內部使用 ref 保存最新 refs 與 onClose，避免呼叫端傳入新陣列或 inline 回呼時反覆拆裝監聽器。
 */
export function useClickOutside(
  refs: ClickOutsideTargetRef | ReadonlyArray<ClickOutsideTargetRef>,
  onClose: () => void,
  enabled = true
): void {
  const refsRef = useRef(refs);
  refsRef.current = refs;

  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;

  useEffect(() => {
    if (!enabled || typeof document === 'undefined') return;

    const handlePointerDown = (event: MouseEvent) => {
      const target = event.target as Node | null;
      if (!target) return;

      const currentRefs = refsRef.current;
      const list: ReadonlyArray<ClickOutsideTargetRef> = Array.isArray(currentRefs)
        ? currentRefs
        : [currentRefs];

      for (let i = 0; i < list.length; i++) {
        const el = list[i]?.current;
        if (el && el.contains(target)) {
          return;
        }
      }
      onCloseRef.current();
    };

    document.addEventListener('mousedown', handlePointerDown);
    return () => {
      document.removeEventListener('mousedown', handlePointerDown);
    };
  }, [enabled]);
}
