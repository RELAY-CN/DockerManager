<script setup lang="ts">
import { computed, ref, watch } from 'vue';
import { APIError, mutate, request, type Cluster, type Node, type Spec } from './api';
const props = defineProps<{ kind: 'nodes' | 'clusters' | 'workloads'; nodes: Node[]; clusters: Cluster[]; editing?: Node | Cluster }>();
const emit = defineEmits<{ created: [token?: string]; close: []; busy: [value: boolean] }>();
const busy = ref(false);
const uncertain = ref(false);
const pendingSpec = ref<Spec>();
const error = ref('');
// 每次打开表单时保留原版本，列表自动刷新不能覆盖编辑内容或推进版本。
const networkNode = props.editing && 'publicHost' in props.editing ? props.editing : undefined;
const group = props.editing && 'members' in props.editing ? props.editing : undefined;
const name = ref(group?.name ?? '');
const host = ref(networkNode?.publicHost ?? '');
const cpu = ref(2000);
const memory = ref(2048);
const slots = ref(10);
const portStart = ref(networkNode?.portStart ?? 25000);
const portEnd = ref(networkNode?.portEnd ?? 26000);
const selected = ref<Record<string, { selected: boolean; priority: number; weight: number }>>({});
for (const { nodeId, priority, weight } of group?.members ?? []) {
  selected.value[nodeId] = { selected: true, priority, weight };
}
const target = ref('');
const image = ref('');
const dataPath = ref('/data');
const containerPort = ref<number>();
const mapping = ref('same');
const protocol = ref('tcp');
const command = ref('[]');
const env = ref('{}');
const label = computed(() => ({ nodes: '节点', clusters: '集群', workloads: '工作负载' })[props.kind]);
watch(() => props.nodes, nodes => {
  for (const node of nodes) selected.value[node.id] ??= { selected: false, priority: 0, weight: 1 };
}, { immediate: true });
watch(busy, value => emit('busy', value), { flush: 'sync' });
async function submit() {
  if (busy.value || (uncertain.value && props.kind !== 'workloads')) return;
  busy.value = true; error.value = '';
  try {
    if (props.kind === 'nodes') {
      const network = { publicHost: host.value.trim(), portStart: portStart.value, portEnd: portEnd.value };
      if (props.editing) {
        await request(`/nodes/${props.editing.id}`, 'PATCH', network);
        emit('created');
        return;
      }
      const result = await request<{ token: string }>('/nodes', 'POST', {
        ...network, name: name.value, cpuMillis: cpu.value, memoryMiB: memory.value,
        maxWorkloads: slots.value, enabled: true
      });
      emit('created', result.token);
    } else if (props.kind === 'clusters') {
      const members = Object.entries(selected.value).filter(([, value]) => value.selected)
        .map(([nodeId, value]) => ({ nodeId, priority: value.priority, weight: value.weight }));
      if (!members.length) throw new Error('请至少选择一个节点');
      const body = { name: name.value, members };
      if (group) await request(`/clusters/${group.id}`, 'PUT', { ...body, expectedRevision: group.revision });
      else await request('/clusters', 'POST', body);
      emit('created');
    } else {
      if (pendingSpec.value) {
        await mutate('/workloads', pendingSpec.value); emit('created'); return;
      }
      const [kind, id] = target.value.split(':');
      if (!id) throw new Error('请选择目标节点或集群');
      let args, variables;
      try { args = JSON.parse(command.value); variables = JSON.parse(env.value); }
      catch { throw new Error('启动参数或环境变量不是有效的 JSON'); }
      if (!Array.isArray(args) || args.some(value => typeof value !== 'string')) throw new Error('启动参数须为字符串数组');
      if (!variables || typeof variables !== 'object' || Array.isArray(variables) || Object.values(variables).some(value => typeof value !== 'string')) throw new Error('环境变量须为字符串键值对象');
      const samePort = mapping.value === 'same';
      if (samePort && 'SERVER_PORT' in variables) throw new Error('同端口模式自动注入 SERVER_PORT，请移除自定义值。');
      if (mapping.value === 'fixed' && !containerPort.value) throw new Error('请填写容器端口');
      const spec: Spec = {
        name: name.value, image: image.value, [kind === 'node' ? 'nodeId' : 'clusterId']: id,
        cpuMillis: cpu.value, memoryMiB: memory.value, dataPath: dataPath.value,
        ports: mapping.value === 'none' ? [] : [{
          containerPort: samePort ? 0 : containerPort.value!, protocol: protocol.value, hostPort: 0,
          ...(samePort && { samePort: true })
        }],
        command: args, env: variables
      };
      pendingSpec.value = spec;
      await mutate('/workloads', spec); emit('created');
    }
  } catch (cause) {
    uncertain.value = cause instanceof APIError && (cause.status === 0 || cause.status >= 500);
    if (!uncertain.value) {
      pendingSpec.value = undefined;
      error.value = group && cause instanceof APIError && cause.status === 409
        ? '集群已被其他管理员修改。请关闭窗口，刷新列表后重新编辑。'
        : cause instanceof Error ? cause.message : '提交失败';
    } else if (props.kind === 'workloads') {
      error.value = '结果未确认。输入已锁定，重试会沿用原请求，也可关闭后查看列表。';
    } else {
      error.value = '结果未确认，请关闭后刷新列表核对。';
      if (props.kind === 'nodes' && !props.editing) error.value += '新节点凭证丢失时，请在原节点换发凭证。';
    }
  }
  finally { busy.value = false; }
}
</script>
<template>
  <form @submit.prevent="submit"><div class="title-line"><h2 id="create-title">{{ group ? '编辑集群 · ' + group.name : networkNode ? '网络设置 · ' + networkNode.name : '新建' + label }}</h2><button type="button" class="quiet" :disabled="busy" aria-label="关闭" @click="emit('close')">✕</button></div>
    <p v-if="networkNode" class="muted">修改域名会同步更新已有实例的连接地址。端口范围必须包含已预留的端口。</p>
    <p v-else-if="kind === 'clusters'" class="muted">先选可用节点中优先级最高的一层，同级按权重随机分配。调整成员不会迁移已有实例。</p>
    <p v-else class="muted">{{ kind === 'nodes' ? '配置可分配容量，保存后获取 Agent 注册凭证。' : '请求受理后由节点执行，实际结果会显示在列表中。' }}</p>
    <fieldset :disabled="busy || uncertain"><label v-if="!networkNode">名称<input v-model="name" required maxlength="100" autofocus /></label>
      <template v-if="kind === 'nodes'"><label>玩家连接地址<input v-model="host" placeholder="node.example.com" required maxlength="253" /><small>填写域名或 IP，不含协议和端口。</small></label></template>
      <template v-if="kind === 'workloads'"><label>调度目标<select v-model="target" required><option disabled value="">选择节点或集群</option><optgroup label="集群"><option v-for="cluster in clusters" :key="cluster.id" :value="`cluster:${cluster.id}`">{{ cluster.name }}</option></optgroup><optgroup label="节点"><option v-for="node in nodes" :key="node.id" :value="`node:${node.id}`" :disabled="!node.enabled">{{ node.name }}</option></optgroup></select></label><label>容器镜像<input v-model="image" placeholder="registry.example.com/game@sha256:…" required maxlength="512" /></label></template>
      <div v-if="kind !== 'clusters' && !editing" class="form-grid"><label>CPU（毫核）<input v-model.number="cpu" type="number" min="100" max="1024000" step="1" required /><small>1000 毫核 = 1 核</small></label><label>内存（MiB）<input v-model.number="memory" type="number" min="64" max="16777216" required /></label></div>
      <template v-if="kind === 'nodes'"><label v-if="!editing">最多工作负载<input v-model.number="slots" type="number" min="1" max="1000" required /></label><div class="form-grid"><label>起始端口<input v-model.number="portStart" type="number" min="1024" max="65535" required /></label><label>结束端口<input v-model.number="portEnd" type="number" :min="portStart" max="65535" required /></label></div><p v-if="!editing" class="hint">容量请扣除系统、Docker 及其他容器的开销。</p></template>
      <template v-if="kind === 'clusters'"><p v-if="!nodes.length" class="hint">请先创建节点。</p><div v-for="node in nodes" :key="node.id" class="member-form"><label class="inline"><input v-model="selected[node.id].selected" type="checkbox" />{{ node.name }}</label><div v-if="selected[node.id].selected" class="form-grid"><label>优先级<input v-model.number="selected[node.id].priority" type="number" min="-1000" max="1000" required /></label><label>权重<input v-model.number="selected[node.id].weight" type="number" min="1" max="10000" required /></label></div></div></template>
      <template v-if="kind === 'workloads'">
        <label>容器数据目录<input v-model="dataPath" required placeholder="/data" /><small>挂载独立数据卷，删除容器后保留数据。</small></label>
        <label>端口映射（容器 → 宿主机）
          <select v-model="mapping">
            <option value="same">同端口 · port → port</option>
            <option value="fixed">固定容器端口 · 例如 5123 → port</option>
            <option value="none">不发布端口</option>
          </select>
          <small v-if="mapping === 'same'">镜像需读取 SERVER_PORT，并监听分配的端口。</small>
        </label>
        <div v-if="mapping !== 'none'" class="form-grid">
          <label v-if="mapping === 'fixed'">容器端口<input v-model.number="containerPort" type="number" min="1" max="65535" placeholder="5123" required /></label>
          <label>协议<select v-model="protocol"><option>tcp</option><option>udp</option></select></label>
        </div>
        <p v-if="mapping !== 'none'" class="hint">宿主机从节点端口池分配端口，在 0.0.0.0 上发布。</p>
        <details><summary>启动参数与环境变量</summary><label>启动参数（JSON 字符串数组）<textarea v-model="command" class="mono" rows="3" /></label><label>环境变量（JSON 字符串对象）<textarea v-model="env" class="mono" rows="3" /></label></details>
      </template>
    </fieldset><p v-if="error" class="alert danger" role="alert">{{ error }}</p><div class="form-actions"><button type="button" :disabled="busy" @click="emit('close')">关闭</button><button class="primary" :disabled="busy || (uncertain && kind !== 'workloads')">{{ busy ? '正在提交…' : uncertain ? '重试原请求' : group ? '保存集群' : networkNode ? '保存网络设置' : `创建${label}` }}</button></div>
  </form>
</template>
