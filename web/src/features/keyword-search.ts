import { APIError, searchStream } from '../api.ts';
import { boundedRead } from './bounded-read.ts';

// The server owns the 15-second search budget and always closes the stream
// with a terminal frame, including partial results. This browser watchdog must
// outlive that budget plus request/response latency: when both timers start at
// 15 seconds, a slow link cancels the response just before the terminal frame
// arrives and turns usable results into a timeout error.
const keywordSearchWatchdog = 20000;

export async function keywordResourceSearch(
  body: Record<string, any>,
  signal: AbortSignal,
  progress: (value: any) => void = () => {},
) {
  let shown = 0;
  return boundedRead(async (transport) => {
    try {
      return await searchStream(body, (value) => {
        shown = value.candidates?.length || 0;
        progress(value);
      }, transport, '/search/resources');
    } catch (error) {
      if (transport.aborted && !signal.aborted) {
        const detail = shown ? `已保留 ${shown} 个资源` : '尚未收到可展示的结果';
        throw new APIError('search_wait_timeout', `等待已满 15 秒，${detail}，未收到最终搜索结果。`, '');
      }
      throw error;
    }
  }, signal, keywordSearchWatchdog);
}
export function resourceTitleQuery(title: string, fallback = '') {
  const clean = title
    .replace(/[._]+/g, ' ')
    .replace(/\[[^\]]*\]/g, ' ')
    .trim();
  const before = clean
    .split(
      /\b(?:19\d{2}|20\d{2}|S\d{1,3}(?:E\d+)?|\d{3,4}p|WEB[- ]?DL|WEBRip|BluRay|HEVC|AVC)\b/i,
    )[0]
    ?.trim();
  return before || fallback || clean;
}
