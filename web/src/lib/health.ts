/**
 * What a plugin's health message carries, taken apart for display.
 *
 * A plugin writes one string: a status code from the upstream where there
 * was one, a reference the upstream's support can look up, and a diagnosis
 * that may run to a paragraph. A table wants the number; the plugin's page
 * wants the paragraph laid out. Neither should have to parse it twice.
 */
export interface Health {
  /** The upstream's HTTP status, when the message names one. */
  status?: number;
  /** A reference id the message quotes, when it does. */
  reference?: string;
  /** The first sentence. */
  title: string;
  /** Everything after it, or "". */
  body: string;
}

/**
 * An HTTP status as words a person can act on.
 *
 * A chip reading `HTTP 401` tells an ops manager nothing; "Refused" tells them
 * the far end said no. The number is still worth keeping, so every call site
 * puts it in a `title` rather than dropping it.
 *
 * Anything under 400 has its own answer. A plugin only quotes a status when
 * its check went wrong, so a 200 in that sentence means the far end answered
 * and the body was not what it should have been -- Observium does this -- and
 * a 3xx means it pointed somewhere the plugin did not follow. Neither is a
 * refusal, which is what falling through used to call them.
 */
export function statusWords(status: number): string {
  if (status < 400) return "Bad answer";
  if (status === 404) return "Not found";
  if (status === 408 || status === 504 || status === 524) return "No answer";
  // Being told to slow down is not being told no: the same call later works.
  if (status === 429) return "Rate limited";
  if (status >= 500) return "Their side failed";
  return "Refused";
}

/**
 * The tone that goes with statusWords, in one place so two pages showing the
 * same chip cannot disagree about it.
 *
 * Never "good". This is only reached from a health message, and a plugin only
 * writes one of those when something went wrong -- a green chip beside a
 * plugin that is not serving was the status being read on its own rather than
 * as part of the sentence quoting it.
 */
export function statusTone(status: number): "attention" | "problem" {
  // Answered, badly; asked to wait; or did not answer in time. Each is worth
  // looking at and none is the far end refusing.
  if (status < 400 || status === 408 || status === 429) return "attention";
  return "problem";
}

export function parseHealth(message: string): Health {
  const text = message.trim();
  const status = /\bHTTP (\d{3})\b/.exec(text);
  const reference = /\breference[:\s]+([A-Za-z0-9][\w-]{5,})/i.exec(text);
  const m = /^(.+?[.!?])(\s+|$)/.exec(text);
  const title = m ? m[1]! : text;
  const body = m ? text.slice(m[0].length).trim() : "";
  return {
    status: status ? Number(status[1]) : undefined,
    reference: reference ? reference[1] : undefined,
    title,
    body,
  };
}

/**
 * Why a plugin is not well, in a few plain words, or "" when its message does
 * not say in a way that can be recognised.
 *
 * A plugin's diagnosis is written for the person fixing it and runs to a
 * paragraph: cnMaestro's rejected key named the token address, two places to
 * look and how regional shards differ. The overview needs the plugin and what
 * kind of trouble it is in; the paragraph is on the plugin's page. Only the
 * first sentence is read, because the advice after it names the very things
 * -- certificates, addresses, settings -- that would misfile it.
 */
export function healthReason(message: string): string {
  const h = parseHealth(message);
  const s = h.title;
  const status = h.status;
  if (status === 401 || /\b(reject|refus|invalid|wrong|incorrect|expired|revoked|not accept|did not accept)\w*\b.{0,60}\b(credential|token|api key|key|password|secret|login|sign-?in)s?\b|\b(credential|token|api key|password|secret)s?\b.{0,40}\b(reject|refus|invalid|expired|revoked|wrong|incorrect)\w*|invalid_client|invalid_grant|unauthori[sz]ed|authfailed/i.test(s)) {
    return "its credentials were rejected";
  }
  if (status === 403 || /\b(permission|forbidden|not allowed|scope)\b/i.test(s)) return "it's missing a permission";
  if (/certificate/i.test(s)) return "there's a certificate problem";
  if (status === 408 || status === 504 || status === 524 || /timed? ?out|took too long|deadline exceeded/i.test(s)) {
    return "it isn't answering in time";
  }
  if (/could ?n[o']t (reach|connect)|cannot (reach|connect)|connection refused|no such host|unreachable|no route to host|dial tcp/i.test(s)) {
    return "it can't be reached";
  }
  if (status === 429 || /rate.?limit|too many requests/i.test(s)) return "it's being rate limited";
  if (status !== undefined && status >= 500) return "the service it uses is failing";
  if (status === 404) return "its address wasn't found";
  if (/not configured|not set\b|missing|waiting on|entered twice|share the address|\brequired\b|could not start/i.test(s)) {
    return "its settings need attention";
  }
  return "";
}

/**
 * A message cut to a line: addresses reduced to their host, a leading
 * `package: ` dropped, parentheses of evidence removed, and at most `max`
 * characters. For quoting what a plugin said where only a line fits.
 */
export function brief(message: string, max = 80): string {
  let s = parseHealth(message).title
    .replace(/https?:\/\/([^/\s]+)\S*/g, "$1")
    .replace(/^[a-z0-9-]+:\s+/i, "")
    .replace(/\s*\([^()]*(\([^()]*\)[^()]*)*\)/g, "")
    .trim();
  if (s.length > max) s = s.slice(0, max - 1).trimEnd().replace(/[,;:]$/, "") + "…";
  return s;
}

/** The first letter up, for a reason that starts a sentence. */
export function sentence(fragment: string): string {
  return fragment ? fragment[0]!.toUpperCase() + fragment.slice(1) + "." : "";
}
