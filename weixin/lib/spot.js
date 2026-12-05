// A notification opens its screen and marks the message or event it is about.
// The mark lasts long enough to see, then the screen is ordinary again.

const HOLD_MS = 2400;

let pending = null;

function arm(spot) {
  pending = spot || null;
}

function take() {
  const v = pending;
  pending = null;
  return v;
}

function fromQuery(q) {
  q = q || {};
  const seq = Number(q.seq) || 0;
  const kind = q.spot || (q.from === 'note' ? 'last' : '');
  return { seq, kind, done: false, timer: null };
}

// Which message to mark. A known seq wins when that message is loaded.
// "latest" is Suki's newest line. "last" is the newest line in the thread.
// "match" is the conversation itself, not a bubble.
function messageSeq(messages, seq, kind) {
  const n = Number(seq) || 0;
  if (n && messages.some((m) => m.seq === n)) return n;
  if (kind === 'match') return 0;
  if (kind === 'latest') {
    for (let i = messages.length - 1; i >= 0; i--) {
      if (messages[i].role === 'assistant' || messages[i].role === 'event') return messages[i].seq;
    }
    return 0;
  }
  if (kind === 'last' || n) {
    const last = messages[messages.length - 1];
    return last ? last.seq : 0;
  }
  return 0;
}

function anchor(seq) {
  return seq ? 'm' + seq : '';
}

// Fields for setData. waiting means the message is not here yet, so don't start the timer.
function paint(mark, messages, thinking) {
  if (!mark || mark.done || (!mark.kind && !mark.seq)) return null;
  if (mark.kind === 'match') return { spotKind: 'match', spotSeq: 0 };
  const wanted = Number(mark.seq) || 0;
  // A new line from Suki is still on its way. Don't mark an older one.
  if (mark.kind === 'latest' && !wanted && thinking) return { spotKind: 'thinking', spotSeq: 0, bottom: 'thinking', waiting: true };
  const seq = messageSeq(messages, mark.seq, mark.kind);
  if (!seq) return null;
  return { spotSeq: seq, spotKind: '', bottom: anchor(seq) };
}

module.exports = { HOLD_MS, arm, take, fromQuery, messageSeq, anchor, paint };
