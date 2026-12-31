// Search over the site's own index (search.json): every word must be found, in a heading, a page's title or the text.
// site.js shows what it finds, and the site's tests ask it for words that are there.

/** The words of a text; a code such as spend_cap_reached is one. */
export const words = (text) => text.toLowerCase().match(/[\p{L}\p{N}_]+/gu) ?? [];

/** Makes an index of search.json quick to ask. */
export function open({ pages, sections }) {
  return sections.map(([page, anchor, heading, text]) => {
    const [slug, title, group] = pages[page];
    return { slug, anchor, heading, title, group, text, inHeading: heading.toLowerCase(), inTitle: title.toLowerCase(), inText: text.toLowerCase() };
  });
}

// How much a word counts where it stands: a whole word more than the start of one, and that more than a part of one.
function weigh(text, word) {
  let best = 0;
  for (let at = text.indexOf(word); at >= 0 && best < 3; at = text.indexOf(word, at + 1)) {
    const starts = at === 0 || !/[\p{L}\p{N}_]/u.test(text[at - 1]);
    const end = at + word.length;
    const ends = end === text.length || !/[\p{L}\p{N}_]/u.test(text[end]);
    best = Math.max(best, starts && ends ? 3 : starts ? 2 : word.length > 2 ? 1 : 0);
  }
  return best;
}

/** The sections that answer a query, best first. */
export function search(index, query, limit = 20) {
  const asked = [...new Set(words(query))];
  if (!asked.length) return [];
  const phrase = query.trim().toLowerCase();
  const found = [];
  for (const s of index) {
    let score = 0, missed = 0;
    for (const word of asked) {
      const heading = weigh(s.inHeading, word), title = weigh(s.inTitle, word), text = weigh(s.inText, word);
      if (heading + title + text === 0) missed++;
      score += heading * 8 + title * 3 + text * 2;
    }
    if (missed === asked.length) continue;
    if (s.inHeading === phrase) score += 60;
    else if (s.inHeading.startsWith(phrase)) score += 20;
    if (asked.length > 1 && s.inText.includes(phrase)) score += 10;
    if (!s.anchor) score += s.inHeading.startsWith(phrase) ? 50 : 4; // a page itself, before its parts and others' of its name
    found.push({ ...s, score, missed });
  }
  // Those with every word; if there are none, those with the most of them.
  const least = Math.min(...found.map((f) => f.missed));
  return found.filter((f) => f.missed === least).sort((a, b) => b.score - a.score).slice(0, limit);
}

/** A piece of the text around the first word that was asked for. */
export function excerpt(text, query, length = 150) {
  const low = text.toLowerCase();
  const at = Math.min(...words(query).map((w) => low.indexOf(w)).filter((i) => i >= 0));
  if (!Number.isFinite(at) || at < length * 0.6) return text.length > length ? text.slice(0, length).trimEnd() + "…" : text;
  const from = text.indexOf(" ", at - length * 0.4) + 1;
  return "…" + text.slice(from, from + length).trim() + (from + length < text.length ? "…" : "");
}
