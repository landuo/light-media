import MarkdownIt from 'markdown-it';
import linkAttributes from 'markdown-it-link-attributes';
import { sanitizeMarketHTML } from './html-sanitize.ts';

// Pinned VersionHistory.vue uses these renderer options and link attributes.
// The note comes from the online plugin market. Keep Markdown formatting and
// strip unsafe raw HTML before the admin UI renders it.
const markdown = new MarkdownIt({ html: true, linkify: true, typographer: true });
markdown.use(linkAttributes, { attrs: { target: '_blank', rel: 'noopener noreferrer' } });

export function renderPluginHistory(note: string): string {
  return note ? sanitizeMarketHTML(markdown.render(note)) : '';
}
