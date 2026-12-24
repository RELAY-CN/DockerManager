export interface Node {
  id: string; name: string; publicHost: string; cpuMillis: number; memoryMiB: number;
  maxWorkloads: number; usedCpuMillis: number; usedMemoryMiB: number; usedSlots: number;
  portStart: number; portEnd: number; freePorts: number; enabled: boolean; ready: boolean; lastSeen: string;
  credentialRequired: boolean;
}
export interface Member { nodeId: string; priority: number; weight: number }
export interface Cluster { id: string; name: string; members: Member[]; revision: number }
export interface Port { containerPort: number; protocol: string; hostPort: number; samePort?: boolean }
export interface Spec {
  name: string; image: string; nodeId?: string; clusterId?: string; cpuMillis: number;
  memoryMiB: number; dataPath: string; ports: Port[]; command?: string[]; env?: Record<string, string>;
}
export interface Workload {
  id: string; spec: Spec; nodeId: string; publicHost: string; desiredState: string;
  observedState: string; revision: number; observedRevision: number; error?: string;
}
export class APIError extends Error {
  constructor(public status: number, message: string) { super(message); }
}
export async function request<T>(path: string, method = 'GET', body?: unknown, key?: string): Promise<T> {
  let response: Response;
  let data: any;
  try {
    response = await fetch(`/api/v1${path}`, {
    method, credentials: 'same-origin', signal: AbortSignal.timeout(20000),
    headers: { ...(body === undefined ? {} : { 'Content-Type': 'application/json' }), ...(key ? { 'Idempotency-Key': key } : {}) },
    body: body === undefined ? undefined : JSON.stringify(body)
    });
    data = await response.json();
  } catch {
    throw new APIError(0, '无法确认请求结果，请刷新后沿用原请求重试');
  }
  if (!response.ok) throw new APIError(response.status, data.error || `请求失败 (${response.status})`);
  return data;
}

/** 响应丢失后相同内容沿用请求 ID；只保存摘要，不把环境变量写入浏览器存储。 */
export async function mutate<T>(path: string, body: unknown): Promise<T> {
  const bytes = new TextEncoder().encode(JSON.stringify([path, body]));
  const hash = Array.from(new Uint8Array(await crypto.subtle.digest('SHA-256', bytes)), v => v.toString(16).padStart(2, '0')).join('');
  const storageKey = `dm.pending.${hash}`;
  const key = sessionStorage.getItem(storageKey) || crypto.randomUUID();
  sessionStorage.setItem(storageKey, key);
  // 后续鉴权失败不能证明上一次未执行，只有成功响应才能清除待确认键。
  const value = await request<T>(path, 'POST', body, key);
  sessionStorage.removeItem(storageKey);
  return value;
}
