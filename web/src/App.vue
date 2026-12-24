<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref } from 'vue';
import { APIError, mutate, request, type Cluster, type Node, type Workload } from './api';
import CreateForm from './CreateForm.vue';

type View = 'workloads' | 'nodes' | 'clusters';
const labels: Record<View, string> = { workloads: '工作负载', nodes: '节点', clusters: '集群' };
const descriptions: Record<View, string> = {
  workloads: '查看容器交付进度，管理运行状态。', nodes: '连接主机，查看心跳与已预留资源。', clusters: '按优先级与权重，将工作负载分配到合适的节点。'
};
const view = ref<View>('workloads');
const authenticated = ref(false);
const initializing = ref(true);
const token = ref('');
const busy = ref(false);
const refreshing = ref(false);
const error = ref('');
const notice = ref('');
const nodes = ref<Node[]>([]);
const clusters = ref<Cluster[]>([]);
const workloads = ref<Workload[]>([]);
const query = ref('');
const showDeleted = ref(false);
const createdToken = ref('');
const form = ref<HTMLDialogElement>();
const editing = ref<Node | Cluster>();
const formGeneration = ref(0);
const formBusy = ref(false);
const confirmation = ref<HTMLDialogElement>();
const pending = ref<{ title: string; description: string; action: () => Promise<void> }>();
const now = ref(Date.now());
const lastUpdated = ref('');
let sessionVersion = 0;
let timer: ReturnType<typeof setInterval>;
const online = (node: Node) => node.enabled && node.ready && now.value - Date.parse(node.lastSeen) < 45000;
const onlineCount = computed(() => nodes.value.filter(online).length);
const nodeName = (id: string) => nodes.value.find(node => node.id === id)?.name || id;
const visibleWorkloads = computed(() => workloads.value.filter(w =>
  (showDeleted.value || w.observedState !== 'deleted') && `${w.spec.name} ${w.spec.image} ${w.id}`.toLowerCase().includes(query.value.toLowerCase())
));
const states: Record<string, string> = { pending: '等待交付', running: '运行中', stopped: '已停止', deleted: '已删除', error: '执行失败' };
const converged = (w: Workload) => w.revision === w.observedRevision && w.desiredState === w.observedState;
const address = (w: Workload, port: number) => `${w.publicHost.includes(':') ? `[${w.publicHost}]` : w.publicHost}:${port}`;

function clearSession() {
  // 旧会话的列表响应可能在退出或重新登录后才到达。
  sessionVersion++;
  refreshing.value = false; authenticated.value = false; createdToken.value = '';
  nodes.value = []; clusters.value = []; workloads.value = [];
  notice.value = ''; pending.value = undefined; formBusy.value = false; editing.value = undefined;
  form.value?.close(); confirmation.value?.close();
}
function fail(cause: unknown) {
  if (cause instanceof APIError && cause.status === 401) clearSession();
  error.value = cause instanceof Error ? cause.message : '请求失败，请重试';
}
async function refresh() {
  if (refreshing.value) return;
  const version = sessionVersion;
  refreshing.value = true;
  try {
    const result = await Promise.all([
      request<Node[]>('/nodes'), request<Cluster[]>('/clusters'), request<Workload[]>('/workloads')
    ]);
    if (version !== sessionVersion) return;
    [nodes.value, clusters.value, workloads.value] = result.map(value => value || []) as [Node[], Cluster[], Workload[]];
    authenticated.value = true;
    lastUpdated.value = new Date().toLocaleTimeString('zh-CN', { hour12: false });
  } catch (cause) {
    if (version === sessionVersion) fail(cause);
  } finally {
    if (version === sessionVersion) refreshing.value = false;
    initializing.value = false;
  }
}
async function login() {
  busy.value = true; error.value = '';
  try { await request('/session', 'POST', { token: token.value }); token.value = ''; await refresh(); }
  catch (cause) { fail(cause); }
  finally { busy.value = false; }
}
async function logout() {
  busy.value = true;
  try {
    await request('/session', 'DELETE');
    clearSession(); error.value = '';
  } catch (cause) { fail(cause); }
  finally { busy.value = false; }
}
async function openForm(item?: Node | Cluster) {
  error.value = ''; notice.value = '';
  editing.value = item;
  formGeneration.value += 1;
  await nextTick(); form.value?.showModal();
}
async function created(value?: string) {
  form.value?.close();
  if (value) createdToken.value = value;
  notice.value = editing.value
    ? view.value === 'clusters' ? '集群已更新，已有实例保留原分配。' : '节点网络设置已保存'
    : view.value === 'workloads' ? '创建请求已受理，Agent 将开始交付。' : '创建成功';
  editing.value = undefined;
  await refresh();
}
function confirm(title: string, description: string, action: () => Promise<void>) {
  pending.value = { title, description, action }; confirmation.value?.showModal();
}
async function execute() {
  if (!pending.value || busy.value) return;
  busy.value = true; error.value = '';
  try { await pending.value.action(); confirmation.value?.close(); await refresh(); }
  catch (cause) { fail(cause); confirmation.value?.close(); }
  finally { busy.value = false; }
}
function changeState(workload: Workload, state: string) {
  confirm(`${states[state]} · ${workload.spec.name}`, state === 'deleted'
    ? '确认删除这个容器？数据卷会保留；只有节点确认删除后才会释放资源。'
    : `将向节点发送${state === 'running' ? '启动' : '停止'}请求，请在列表中确认实际状态。`, async () => {
      await mutate(`/workloads/${workload.id}/state`, { state }); notice.value = '操作已受理，正在等待节点确认。';
    });
}
function toggleNode(node: Node) {
  confirm(`${node.enabled ? '禁用' : '启用'}节点 · ${node.name}`, node.enabled
    ? '禁用后节点不能拉取或回报任务，也不会接收新调度。已有容器会继续运行。'
    : '启用后将恢复节点通信；新的心跳就绪后才能接受调度。', async () => {
      await request(`/nodes/${node.id}`, 'PATCH', { enabled: !node.enabled });
    });
}
function rotateCredential(node: Node) {
  confirm(`换发凭证 · ${node.name}`, '旧凭证会立即失效，现有容器继续运行。请将新凭证写入该节点的新版 Agent 配置并重启 Agent，再确认心跳恢复。', async () => {
    const version = sessionVersion;
    const result = await request<{ token: string }>(`/nodes/${node.id}/rotate-credential`, 'POST');
    if (version === sessionVersion) createdToken.value = result.token;
  });
}
onMounted(() => {
  refresh();
  timer = setInterval(() => { now.value = Date.now(); if (authenticated.value && !document.hidden) refresh(); }, 10000);
});
onUnmounted(() => clearInterval(timer));
</script>

<template>
  <a class="skip-link" href="#main">跳转到主要内容</a>
  <div v-if="initializing" class="login-wrap" role="status">正在连接控制面…</div>
  <main v-else-if="!authenticated" id="main" class="login-wrap">
    <form class="login-card" @submit.prevent="login">
      <div class="brand-mark" aria-hidden="true">DM</div>
      <p class="eyebrow">RELAY-CN / INFRASTRUCTURE</p>
      <h1>登录控制面板</h1>
      <p class="muted">管理节点、分配资源，让每一台服务器都有迹可循。</p>
      <label>管理员密钥<input v-model="token" type="password" autocomplete="current-password" required autofocus /></label>
      <p v-if="error" class="alert danger" role="alert">{{ error }}</p>
      <button class="primary full" :disabled="busy">{{ busy ? '正在登录…' : '登录' }}</button>
      <p class="hint">请使用管理员提供的凭证。登录状态最长保留 8 小时。</p>
    </form>
  </main>
  <div v-else class="app-shell">
    <aside class="sidebar">
      <div class="brand"><span class="brand-mark" aria-hidden="true">DM</span><div>DockerManager<small>RELAY-CN 控制面板</small></div></div>
      <nav aria-label="主要导航">
        <button v-for="(label, key) in labels" :key="key" :aria-current="view === key ? 'page' : undefined" @click="view = key; query = ''">
          <span>{{ label }}</span><span class="nav-count">{{ key === 'nodes' ? nodes.length : key === 'clusters' ? clusters.length : workloads.filter(w => w.observedState !== 'deleted').length }}</span>
        </button>
      </nav>
      <div class="sidebar-foot"><span class="dot" />{{ onlineCount }} / {{ nodes.length }} 节点可调度</div>
    </aside>
    <div class="workspace">
      <header class="topbar"><span>基础设施 / {{ labels[view] }}</span><button class="quiet" :disabled="busy" @click="logout">退出登录</button></header>
      <main id="main" class="content">
        <div class="page-heading"><div><p class="eyebrow">基础设施管理</p><h1>{{ labels[view] }}</h1><p class="muted">{{ descriptions[view] }}</p></div><button class="primary" :disabled="busy || (view === 'nodes' && !!createdToken)" @click="openForm()">＋ 新建{{ labels[view] }}</button></div>
        <div v-if="error" class="alert danger" role="alert">{{ error }}<button class="quiet" @click="error = ''; refresh()">重试</button></div>
        <div v-if="notice" class="alert" role="status">{{ notice }}<button class="quiet" aria-label="关闭提示" @click="notice = ''">关闭</button></div>
        <section v-if="createdToken" class="token-panel" aria-label="新节点凭证"><h2>保存节点凭证</h2><p>凭证仅展示这一次。请复制到 Agent 部署配置中。</p><code>{{ createdToken }}</code><button @click="createdToken = ''">已保存，关闭</button></section>
        <div class="toolbar"><label v-if="view === 'workloads'" class="search"><span class="sr-only">搜索工作负载</span><input v-model="query" placeholder="搜索名称、镜像或 ID" type="search" /></label><label v-if="view === 'workloads'" class="inline"><input v-model="showDeleted" type="checkbox" />显示已删除</label><span class="hint updated">更新于 {{ lastUpdated }}</span><button :disabled="refreshing" @click="refresh">{{ refreshing ? '刷新中…' : '刷新' }}</button></div>

        <section v-if="view === 'workloads'" aria-label="工作负载列表" class="list-panel">
          <div v-if="!visibleWorkloads.length" class="empty"><h2>{{ query ? '没有匹配的工作负载' : '还没有工作负载' }}</h2><p class="muted">{{ query ? '试试其他名称或镜像。' : '先连接节点，再创建第一个容器。' }}</p></div>
          <article v-for="workload in visibleWorkloads" :key="workload.id" class="workload-row">
            <div class="workload-main"><div class="title-line"><h2>{{ workload.spec.name }}</h2><span class="badge" :class="workload.observedState">{{ states[workload.observedState] || workload.observedState }}</span><span v-if="!converged(workload)" class="badge pending">正在同步</span></div><p class="mono muted wrap">{{ workload.spec.image }}</p><p class="hint">{{ nodeName(workload.nodeId) }} · {{ workload.spec.cpuMillis / 1000 }} 核 · {{ workload.spec.memoryMiB }} MiB</p><p v-if="!converged(workload)" class="hint">期望：{{ states[workload.desiredState] }} · 修订 {{ workload.observedRevision }} / {{ workload.revision }}</p><p v-for="port in workload.spec.ports" :key="`${port.containerPort}/${port.protocol}`" class="mono address">{{ address(workload, port.hostPort) }} <span class="hint">{{ port.protocol.toUpperCase() }} · 容器 {{ port.containerPort }} → 宿主 {{ port.hostPort }}</span></p><p v-if="workload.error" class="error-text wrap" role="status">{{ workload.error }}</p><details><summary>实例标识</summary><code class="wrap">{{ workload.id }}</code></details></div>
            <div v-if="workload.desiredState !== 'deleted'" class="row-actions"><button :disabled="!converged(workload) || workload.observedState === 'running'" @click="changeState(workload, 'running')">启动</button><button :disabled="!converged(workload) || workload.observedState === 'stopped'" @click="changeState(workload, 'stopped')">停止</button><button class="danger-text" @click="changeState(workload, 'deleted')">删除</button></div>
          </article>
        </section>
        <section v-else-if="view === 'nodes'" class="node-grid" aria-label="节点列表">
          <div v-if="!nodes.length" class="empty list-panel"><h2>连接第一台主机</h2><p class="muted">新建节点后，使用节点凭证部署 Agent。</p></div>
          <article v-for="node in nodes" :key="node.id" class="node-card"><div class="title-line"><h2>{{ node.name }}</h2><span class="badge" :class="online(node) ? 'running' : 'pending'">{{ !node.enabled ? '已禁用' : online(node) ? '可调度' : '未就绪' }}</span></div><p class="mono muted wrap">{{ node.publicHost }}</p><dl class="resources"><div><dt>CPU 预留</dt><dd>{{ node.usedCpuMillis / 1000 }} / {{ node.cpuMillis / 1000 }} 核</dd><progress :value="node.usedCpuMillis" :max="node.cpuMillis" aria-label="CPU 预留" /></div><div><dt>内存预留</dt><dd>{{ node.usedMemoryMiB }} / {{ node.memoryMiB }} MiB</dd><progress :value="node.usedMemoryMiB" :max="node.memoryMiB" aria-label="内存预留" /></div><div><dt>实例数</dt><dd>{{ node.usedSlots }} / {{ node.maxWorkloads }}</dd></div><div><dt>端口范围</dt><dd>{{ node.portStart }}–{{ node.portEnd }}</dd></div></dl><p class="hint">最后心跳：{{ node.lastSeen.startsWith('0001') ? '尚未注册' : new Date(node.lastSeen).toLocaleString('zh-CN') }}</p><p class="hint">可用端口 {{ node.freePorts }} 个</p>
            <p v-if="node.credentialRequired" class="hint">请换发节点凭证并升级 Agent。</p>
            <button @click="openForm(node)">网络设置</button>
            <button class="quiet" :disabled="busy || !!createdToken" @click="rotateCredential(node)">换发凭证</button>
            <button class="quiet" @click="toggleNode(node)">{{ node.enabled ? '禁用节点' : '启用节点' }}</button></article>
        </section>
        <section v-else class="node-grid" aria-label="集群列表"><div v-if="!clusters.length" class="empty list-panel"><h2>建立调度池</h2><p class="muted">将节点加入集群，再配置优先级与分配权重。</p></div><article v-for="cluster in clusters" :key="cluster.id" class="node-card"><h2>{{ cluster.name }}</h2><p class="hint">{{ cluster.members.length }} 个节点 · 优先使用数值更高的优先级</p><ul class="members"><li v-for="member in cluster.members" :key="member.nodeId"><span>{{ nodeName(member.nodeId) }}</span><span class="hint">优先级 {{ member.priority }} · 权重 {{ member.weight }}</span></li></ul>
            <button @click="openForm(cluster)">编辑集群</button>
            <details><summary>集群标识</summary><code class="wrap">{{ cluster.id }}</code></details></article></section>
      </main>
    </div>
    <dialog ref="form" aria-labelledby="create-title" @cancel="formBusy && $event.preventDefault()"><CreateForm :key="`${view}-${formGeneration}`" :kind="view" :editing="editing" :nodes="nodes" :clusters="clusters" @busy="formBusy = $event" @created="created" @close="form?.close()" /></dialog>
    <dialog ref="confirmation" aria-labelledby="confirm-title" @cancel="busy && $event.preventDefault()"><h2 id="confirm-title">{{ pending?.title }}</h2><p class="muted">{{ pending?.description }}</p><div class="form-actions"><button :disabled="busy" @click="confirmation?.close()">返回</button><button class="primary" :disabled="busy" @click="execute">{{ busy ? '提交中…' : '确认操作' }}</button></div></dialog>
  </div>
</template>
