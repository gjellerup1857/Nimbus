import { h } from 'preact';
import { showAISidebar } from '../../state/ui';
import { playUISound } from '../../utils/soundHaptics';
import { GlowIcon } from './LineIcons';

export function AIAssistantButton() {
  if (showAISidebar.value) {
    return null;
  }

  return (
    <button
      type="button"
      class="nraft-assistant-fab"
      onClick={() => {
        showAISidebar.value = true;
        playUISound('ai');
      }}
      title="開啟 Glow"
      aria-label="Glow"
    >
      <span class="nraft-assistant-fab__sparkle" aria-hidden="true">
        <GlowIcon size={40} />
      </span>
      <span class="nraft-assistant-fab__text">Glow</span>
    </button>
  );
}
