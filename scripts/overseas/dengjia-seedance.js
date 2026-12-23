// Install through the overseas task-plugin registry. Only the three international
// groups accept these IDs; never fall back to the similarly named Doubao models.
const V20 = 'dreamina-seedance-2-0-260128-max';
const V25 = 'dreamina-seedance-2-5-260628-max';
const V26 = 'dreamina-seedance-2-6-261215-max';
const V26Flash = 'dreamina-seedance-2-6-flash-261215-max';
const S20 = 'dreamina-seedance-2-0';
const S25 = 'dreamina-seedance-2-5';
const S26 = 'dreamina-seedance-2-6';
const S26Flash = 'dreamina-seedance-2-6-flash';
const upstream = { [S20]: V20, [S25]: V25, [S26]: V26, [S26Flash]: V26Flash };
const PATH = '/v1/contents/generations/tasks';
const rates = { '480p': 9607.5, '720p': 21600, '1080p': 48600, '4k': 194400 };
const flashRates = { '720p': 22560, '1080p': 48960 };

function schema(resolutions) {
  return {
    tokens: { type: 'number', unit: 'token', description: { en: 'Video generation unit price', zh: '视频生成单价' } },
    resolution: { enum: resolutions, description: { en: 'Output video resolution', zh: '输出视频分辨率' } },
    video_input: {
      enum: ['none', 'video'],
      enumLabels: { none: { en: 'Without input video', zh: '无输入视频' }, video: { en: 'With input video', zh: '有输入视频' } },
      description: { en: 'Reference video input', zh: '参考视频输入' },
    },
  };
}

const examples = [
  { label: '720p 5s', facts: { tokens: 108000, resolution: '720p', video_input: 'none' } },
  { label: '1080p 5s + 4s video', facts: { tokens: 437400, resolution: '1080p', video_input: 'video' } },
];

export const meta = {
  apiVersion: 1, key: 'dengjia-seedance', version: '1.2.1', name: 'Dengjia Seedance International',
  author: { name: 'NexusReach' }, icon: 'ByteDance.Color',
  description: { en: 'International Seedance video generation', zh: '国际版 Seedance 视频生成' },
  baseUrl: 'https://apihub.dengjia-ai.com', models: [...Object.keys(upstream), ...Object.values(upstream)],
  protocols: ['openai_video'], fetchMode: 'per_task', requiredCapabilities: ['media-duration@1'],
  usageSchema: schema(['480p', '720p', '1080p', '4k']), usageExamples: examples,
  usageProfiles: [
    { models: [S25, V25], schema: schema(['480p', '720p', '1080p']), examples },
    // The provider's 2.6 4K no-video rule currently falls through to the 1080p rate.
    // Dengjia only lists 720p and 1080p for international Flash.
    { models: [S26, V26, S26Flash, V26Flash], schema: schema(['720p', '1080p']), examples },
  ],
};

function option(req, names, fallback) {
  let result;
  for (const src of [req, req.metadata || {}]) {
    for (const name of names) {
      if (src[name] === undefined) continue;
      if (result !== undefined) throw new Error('Duplicate ' + names[0]);
      result = src[name];
    }
  }
  return result === undefined ? fallback : result;
}

function media(type, url, role) {
  // Numeric asset handles belong to the shared supplier account, not the caller.
  if (typeof url !== 'string' || !/^https:\/\/[^\s/@?#]+\/[^\s]+$/i.test(url)) throw new Error('Public HTTPS media URL required');
  const roles = { image_url: ['reference_image', 'first_frame', 'last_frame', 'subject', 'environment'], video_url: ['reference_video'], audio_url: ['reference_audio'] };
  if (!roles[type].includes(role)) throw new Error('Invalid media role');
  return { type, [type]: { url }, role };
}

function normalize(req, ctx) {
  if (!meta.models.includes(ctx.model) || !req || typeof req !== 'object' || Array.isArray(req)) throw new Error('Invalid Seedance request');
  // Protocol decoding may precede channel selection. Only the pinned version may reach the supplier.
  const model = upstream[ctx.model] || ctx.model;
  if (ctx.upstreamModel && ctx.upstreamModel !== ctx.model && ctx.upstreamModel !== model) throw new Error('Seedance model mapping mismatch');
  if (req.metadata !== undefined && (!req.metadata || typeof req.metadata !== 'object' || Array.isArray(req.metadata))) throw new Error('Invalid metadata');
  if (option(req, ['frames']) !== undefined) throw new Error('Use seconds instead of frames');
  let duration = option(req, ['duration', 'seconds'], 5);
  if (typeof duration === 'string' && /^\d{1,2}$/.test(duration)) duration = Number(duration);
  const max = model === V25 ? 30 : 15;
  if (!Number.isInteger(duration) || duration < 4 || duration > max) throw new Error('Duration must be 4 to ' + max + ' whole seconds');
  const size = option(req, ['resolution', 'size'], '720p');
  const resolution = typeof size === 'string' ? size.trim().toLowerCase() : '';
  const profile = meta.usageProfiles.find(p => p.models.includes(model));
  if (!(profile ? profile.schema : meta.usageSchema).resolution.enum.includes(resolution)) throw new Error('Unsupported Seedance resolution for this model');
  const ratio = option(req, ['ratio', 'aspect_ratio'], 'adaptive');
  if (!['16:9', '9:16', '1:1', '4:3', '3:4', '21:9', 'adaptive'].includes(ratio)) throw new Error('Invalid aspect ratio');
  const content = [];
  const prompt = option(req, ['prompt'], '');
  if (typeof prompt !== 'string') throw new Error('Invalid prompt');
  if (prompt.trim()) content.push({ type: 'text', text: prompt });
  const images = option(req, ['images'], []);
  if (!Array.isArray(images) || images.length > 9) throw new Error('Expected up to nine image URLs');
  const image = option(req, ['image', 'input_reference']);
  if (image !== undefined) content.push(media('image_url', image, 'first_frame'));
  for (const url of images) content.push(media('image_url', url, 'reference_image'));
  const items = option(req, ['content'], []);
  if (!Array.isArray(items) || items.length > 32) throw new Error('Invalid content list');
  for (const item of items) {
    if (item && item.type === 'text' && typeof item.text === 'string' && item.text.trim()) {
      content.push({ type: 'text', text: item.text });
    } else if (item && ['image_url', 'video_url', 'audio_url'].includes(item.type)) {
      const type = item.type;
      content.push(media(type, item[type] && item[type].url, item.role || 'reference_' + type.split('_')[0]));
    } else throw new Error('Invalid Seedance content item');
  }
  if (!content.length || content.filter(x => x.type === 'image_url').length > 9 || content.filter(x => x.type === 'video_url').length > 3 || content.filter(x => x.type === 'audio_url').length > 3) throw new Error('Invalid number of input materials');
  const body = { model, content, resolution, duration, ratio };
  for (const key of ['watermark', 'generate_audio', 'camera_fixed', 'return_last_frame']) {
    const value = option(req, [key]);
    if (value !== undefined) {
      if (typeof value !== 'boolean') throw new Error('Expected boolean ' + key);
      body[key] = value;
    }
  }
  const seed = option(req, ['seed']);
  if (seed !== undefined) {
    if (!Number.isInteger(seed) || seed < -1 || seed > 2147483647) throw new Error('Invalid seed');
    body.seed = seed;
  }
  return body;
}

function probes(body) {
  return body.content.filter(x => x.type === 'video_url').map((v, i) => ({ key: 'video_' + i, source: v.video_url.url }));
}

export function buildSubmitRequest(ctx) {
  const body = normalize(ctx.requestBody, ctx);
  return { url: ctx.baseUrl + PATH, method: 'POST', headers: { Authorization: 'Bearer ' + ctx.apiKey, 'Content-Type': 'application/json' }, body, mediaProbes: probes(body) };
}

export function extractUsage(ctx) {
  if (ctx.usagePurpose === 'billing_ratios') return null;
  const body = normalize(ctx.requestBody, ctx);
  let input = 0;
  for (const probe of probes(body)) {
    const seconds = ctx.mediaDurations && ctx.mediaDurations[probe.key];
    if (!Number.isFinite(seconds) || seconds <= 0 || (input += seconds) > 15) throw new Error('Invalid or excessive reference video duration');
  }
  // Flash includes a terminal frame (97 frames for 4s at 24 fps). Reserve at the
  // largest published frame size per tier; actual usage replaces this estimate.
  const seconds = body.duration + input;
  const tokens = body.model === V26Flash
    ? Math.ceil((seconds * 24 + 1) * flashRates[body.resolution] / 24)
    : Math.ceil(seconds * rates[body.resolution]);
  return { tokens, resolution: body.resolution, video_input: input ? 'video' : 'none' };
}

function taskOf(data) {
  return data && (data.task || data.data || data) || {};
}

function taskID(id) {
  if (typeof id !== 'string' || !/^[A-Za-z0-9_-]{1,128}$/.test(id)) throw new Error('Invalid supplier task ID');
  return id;
}

export function parseSubmitResponse(ctx, resp) {
  const task = taskOf(resp.body);
  const body = normalize(ctx.requestBody, ctx);
  return { taskId: taskID(task.id || task.task_id), taskData: { status: 'queued' }, state: { resolution: body.resolution, video_input: probes(body).length ? 'video' : 'none' } };
}

export function buildQueryRequest(ctx) {
  return { url: ctx.baseUrl + PATH + '/' + taskID(ctx.taskId), method: 'GET', headers: { Authorization: 'Bearer ' + ctx.apiKey } };
}

function resultURL(task) {
  const url = (task.outputs && task.outputs[0]) || (task.content && task.content.video_url) || task.video_url;
  return typeof url === 'string' && /^https:\/\/[^\s/@?#]+\/[^\s]+$/i.test(url) ? url : '';
}

function billableTokens(task) {
  const usage = task.usage || {};
  const tokens = usage.completion_tokens === undefined ? usage.total_tokens : usage.completion_tokens;
  return Number.isInteger(tokens) && tokens > 0 && tokens <= 2147483647 ? tokens : 0;
}

export function parseTaskResult(ctx, data) {
  const task = taskOf(data);
  if (task.id && task.id !== ctx.taskId) return { status: 'UNKNOWN', reason: 'Supplier task ID mismatch' };
  const status = String(task.status || '').toLowerCase();
  if (['pending', 'queued'].includes(status)) return { status: 'QUEUED', progress: '10%' };
  if (['processing', 'running', 'in_progress'].includes(status)) return { status: 'IN_PROGRESS', progress: '50%' };
  if (['failed', 'error', 'cancelled', 'canceled', 'expired'].includes(status)) return { status: 'FAILURE', reason: 'Seedance task ' + status };
  if (!['completed', 'succeeded', 'success'].includes(status)) return { status: 'UNKNOWN', reason: 'Unknown Seedance state' };
  const url = resultURL(task);
  const tokens = billableTokens(task);
  if (!url || !tokens || !ctx.state || (task.resolution && String(task.resolution).toLowerCase() !== ctx.state.resolution)) {
    return { status: 'UNKNOWN', reason: 'Incomplete Seedance output or billing evidence' };
  }
  return { status: 'SUCCESS', progress: '100%', url, completionTokens: tokens, totalTokens: tokens };
}

export function extractUsageOnComplete(ctx, result, data) {
  if (result.status !== 'SUCCESS') return null;
  return { tokens: billableTokens(taskOf(data)), resolution: ctx.state.resolution, video_input: ctx.state.video_input };
}

export function listArtifacts(task) {
  return task.status === 'SUCCESS' && resultURL(taskOf(task.data)) ? [{ key: 'video', type: 'video' }] : [];
}

export function buildContentRequest(ctx) {
  const url = resultURL(taskOf(ctx.data));
  if (ctx.artifactKey !== 'video' || !url) throw new Error('Video not available');
  return { url, method: ctx.clientRequest.method, credentialless: true };
}

export const protocols = {
  openai_video: {
    decodeRequest(ctx) {
      if (!ctx.body || ctx.body.kind !== 'json') throw new Error('JSON body required');
      const body = normalize(ctx.body.value, ctx);
      const action = body.content.some(x => x.type !== 'text') ? 'image_to_video' : 'text_to_video';
      return { kind: 'submit', model: ctx.model, action, requestBody: body };
    },
    render(ctx, view) {
      if (view.status !== 'SUCCESS') return {};
      const task = taskOf(view.data);
      const url = resultURL(task);
      return { url, content: { video_url: url }, usage: { completion_tokens: billableTokens(task) } };
    },
  },
};
