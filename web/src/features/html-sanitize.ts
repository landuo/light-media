import filterXSS from 'xss';

// Third-party plugin notes and messages are rendered in the admin origin.
// Keep Markdown's formatting tags, but strip scripts, event handlers and
// unsafe URL schemes so no remote HTML can run inside the session.
const allow = [
  'a', 'b', 'blockquote', 'br', 'code', 'del', 'em', 'h1', 'h2', 'h3', 'h4',
  'h5', 'h6', 'hr', 'i', 'img', 'li', 'ol', 'p', 'pre', 's', 'span', 'strong',
  'sub', 'sup', 'table', 'tbody', 'td', 'th', 'thead', 'tr', 'ul',
];
const options = {
  whiteList: Object.fromEntries(
    allow.map((tag) => [
      tag,
      tag === 'a'
        ? ['href', 'title', 'target', 'rel']
        : tag === 'img'
          ? ['src', 'alt', 'title']
          : [],
    ]),
  ),
  stripIgnoreTag: true,
  stripIgnoreTagBody: ['script', 'style'],
  allowCommentTag: false,
};
export function sanitizeMarketHTML(value: string): string {
  return value ? filterXSS(value, options) : '';
}
