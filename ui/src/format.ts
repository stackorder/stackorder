import { splitQualifiedStackKey, type Backend, type Module, type PlanSummary } from './api/types';

/** Default GitHub web origin, used when the API gives no link to derive one from. */
export const GITHUB_ORIGIN = 'https://github.com';

/** Shortens a commit SHA for display. */
export function shortSha(sha: string | undefined): string {
  return sha ? sha.slice(0, 7) : '';
}

/** Shortens a UUID to its first block for display. */
export function shortId(id: string): string {
  return id.split('-')[0] ?? id;
}

/** Returns an absolute http or https URL from API data, or undefined for anything else, such as javascript: or data:. */
export function safeUrl(link: string | undefined): string | undefined {
  if (!link) return undefined;
  try {
    const url = new URL(link);
    return url.protocol === 'https:' || url.protocol === 'http:' ? url.href : undefined;
  } catch {
    return undefined;
  }
}

/** Returns the web origin of a GitHub link, so GitHub Enterprise links stay on their host. */
export function githubOrigin(link: string | undefined): string {
  const safe = safeUrl(link);
  return safe ? new URL(safe).origin : GITHUB_ORIGIN;
}

/** Link to a pull request. */
export function pullUrl(repo: string, number: number, origin = GITHUB_ORIGIN): string {
  return `${origin}/${repo}/pull/${number}`;
}

/** Link to a commit. */
export function commitUrl(repo: string, sha: string, origin = GITHUB_ORIGIN): string {
  return `${origin}/${repo}/commit/${sha}`;
}

/** Link to an issue. */
export function issueUrl(repo: string, number: number, origin = GITHUB_ORIGIN): string {
  return `${origin}/${repo}/issues/${number}`;
}

/** The S3 object key of a stack's state, including the workspace prefix. */
export function stateObjectKey(backend: Backend, workspace?: string): string | undefined {
  if (!backend.key) return undefined;
  if (!workspace || workspace === 'default') return backend.key;
  const prefix = backend.workspace_key_prefix ?? 'env:';
  return `${prefix}/${workspace}/${backend.key}`;
}

// Keep the recognized hostnames in sync with internal/config/endpoint.go.
const AWS_S3_HOST = /^(?:[a-z0-9-]+\.)*s3(?:-accesspoint)?(?:-fips)?(?:\.dualstack)?[.-]([a-z]{2}(?:-[a-z]+)+-[0-9]+)\.(?:vpce\.)?(?:amazonaws\.com(?:\.cn)?|api\.aws)$/;

/** Only link AWS S3 endpoints served by the commercial console. */
export function isAwsS3Endpoint(endpoint: string | undefined): boolean {
  const trimmed = endpoint?.trim();
  if (!trimmed) return true;
  try {
    const url = new URL(trimmed.includes('://') ? trimmed : `https://${trimmed}`);
    if (!['https:', 'http:'].includes(url.protocol) || url.port || url.pathname !== '/') return false;
    const host = url.hostname.replace(/\.$/, '');
    if (host === 's3.amazonaws.com') return true;
    const region = AWS_S3_HOST.exec(host)?.[1];
    return !!region && !region.startsWith('cn-') && !region.startsWith('us-gov-');
  } catch {
    return false;
  }
}

/**
 * Link to a stack's state object in the S3 console, or undefined for non-S3 backends and for
 * S3-compatible services such as Cloudflare R2 or MinIO, which the AWS console cannot show.
 */
export function s3ConsoleUrl(backend: Backend | undefined, workspace?: string): string | undefined {
  if (backend?.type !== 's3' || !backend.bucket || !isAwsS3Endpoint(backend.endpoint)) return undefined;
  const bucket = encodeURIComponent(backend.bucket);
  const key = stateObjectKey(backend, workspace);
  const params = new URLSearchParams();
  if (backend.region) params.set('region', backend.region);
  if (!key) {
    const qs = params.toString();
    return `https://s3.console.aws.amazon.com/s3/buckets/${bucket}${qs ? `?${qs}` : ''}`;
  }
  params.set('bucketType', 'general');
  params.set('prefix', key);
  return `https://s3.console.aws.amazon.com/s3/object/${bucket}?${params.toString()}`;
}

/** The s3:// URI of a stack's state, for display. */
export function stateUri(backend: Backend, workspace?: string): string {
  const key = stateObjectKey(backend, workspace);
  return `s3://${backend.bucket ?? '?'}${key ? `/${key}` : ''}`;
}

/** Total resource actions of a plan summary. */
export function summaryTotal(s: PlanSummary): number {
  return s.adds + s.changes + s.destroys + s.replaces + (s.imports ?? 0) + (s.moves ?? 0) + (s.forgets ?? 0);
}

/** A module key without its @ref suffix, which is how the modules list is searched. */
export function moduleBaseKey(key: string): string {
  const at = key.lastIndexOf('@');
  return at > key.lastIndexOf('/') ? key.slice(0, at) : key;
}

/** A short display label for a module node. */
export function moduleLabel(m: Pick<Module, 'key' | 'kind' | 'path'>): string {
  if (m.kind === 'registry') return m.key.replace(/^registry:/, '');
  if (m.kind === 'local') return m.path ?? (splitQualifiedStackKey(m.key).key || m.key);
  return m.key;
}

/** Splits "owner/repo" into its parts. */
export function splitRepo(fullName: string): { owner: string; name: string } {
  const [owner = '', name = ''] = fullName.split('/');
  return { owner, name };
}

/** Path of a repository's graph page. */
export function repoPath(fullName: string, query?: Record<string, string | undefined>): string {
  const { owner, name } = splitRepo(fullName);
  const params = new URLSearchParams();
  for (const [k, v] of Object.entries(query ?? {})) if (v) params.set(k, v);
  const qs = params.toString();
  return `/repos/${encodeURIComponent(owner)}/${encodeURIComponent(name)}${qs ? `?${qs}` : ''}`;
}

/** Human label for a status-like identifier. */
export function humanize(value: string): string {
  return value.replace(/_/g, ' ');
}

/** English plural helper. */
export function plural(n: number, one: string, many = `${one}s`): string {
  return `${n} ${n === 1 ? one : many}`;
}
