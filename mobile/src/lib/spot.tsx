import { useEffect, useState, type ReactNode } from 'react';
import { View, type ViewStyle } from 'react-native';
import { useTheme } from '@/theme/ThemeProvider';

export const SPOT_MS = 2400;

/** One query value. expo-router may hand a key back as an array. */
export function one(v: string | string[] | undefined): string {
  return Array.isArray(v) ? (v[0] ?? '') : (v ?? '');
}

export function seqOf(v: string | string[] | undefined): number {
  const n = Number(one(v));
  return Number.isFinite(n) && n > 0 ? n : 0;
}

/**
 * Which message a notification is pointing at.
 * A known seq wins when that message is loaded. "latest" is Suki's newest line.
 * "last" is the newest line in the thread. "match" is the conversation, not a bubble.
 */
export function messageTarget(messages: { seq: number; role: string }[], seq: number, kind: string): number {
  if (seq && messages.some((m) => m.seq === seq)) return seq;
  if (kind === 'match') return 0;
  if (kind === 'latest') {
    for (let i = messages.length - 1; i >= 0; i--) {
      if (messages[i].role === 'assistant' || messages[i].role === 'event') return messages[i].seq;
    }
    return 0;
  }
  if (kind === 'last' || seq) return messages.length ? messages[messages.length - 1].seq : 0;
  return 0;
}

/** The part of a date plan a notification is about, or the part on screen now. */
export function dateSection(status: string, asked: string): string {
  if (!asked) return '';
  if (asked === 'venues' && status === 'voting') return 'venues';
  if (asked === 'time' && status === 'scheduling') return 'time';
  if ((asked === 'confirmed' || asked === 'plan') && status === 'confirmed') return 'confirmed';
  if (status === 'voting') return 'venues';
  if (status === 'scheduling') return 'time';
  if (status === 'confirmed') return 'confirmed';
  return 'status';
}

export function spotFrame(color: string): ViewStyle {
  return { borderRadius: 18, borderWidth: 2, borderColor: color, padding: 2 };
}

/** True for a short while after a notification opens this screen. */
export function useSpot(armed: boolean): boolean {
  const [on, setOn] = useState(false);
  useEffect(() => {
    if (!armed) return;
    setOn(true);
    const t = setTimeout(() => setOn(false), SPOT_MS);
    return () => clearTimeout(t);
  }, [armed]);
  return on;
}

export function Mark({ on, children }: { on: boolean; children: ReactNode }) {
  const t = useTheme();
  return <View style={on ? spotFrame(t.accent) : undefined}>{children}</View>;
}
