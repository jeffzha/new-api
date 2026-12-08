// https://help.aliyun.com/zh/model-studio/happywan-video-generation-api-reference
// Type-61 binding keeps existing Alibaba image and Wan routes unchanged.
export const meta = {
  apiVersion: 1, key: "alibaba-happywan", name: "Alibaba HappyWan",
  icon: "Bailian.Color", version: "1.0.0", author: { name: "QuantumNous" },
  description: { en: "HappyWan video generation via Alibaba Cloud Bailian", zh: "阿里云百炼 HappyWan 视频生成" },
  models: ["happywan", "happywan-prime"], fetchMode: "per_task",
  usageSchema: {
    input_seconds: { type: "number", unit: "second", description: { en: "Input video unit price", zh: "输入视频单价" } },
    output_seconds: { type: "number", unit: "second", description: { en: "Video generation unit price", zh: "视频生成单价" } },
    resolution: { enum: ["480P", "720P", "1080P"], description: { en: "Output video resolution", zh: "输出视频分辨率" } },
  },
  routes: [
    { method: "POST", path: "/happywan/api/v1/services/aigc/video-generation/video-synthesis", type: "submit", decode: "createTask", render: "taskCreated" },
    { method: "GET", path: "/happywan/api/v1/tasks/:task_id", type: "query", render: "taskStatus" },
  ],
  protocols: ["openai_video"],
};

const PARAMETER_KEYS = ["reference_task_type", "resolution", "ratio", "duration", "audio", "return_last_frame", "output_format", "watermark"];
const PIXEL_SIZES = {
  "480P": { "16:9": "854*480", "4:3": "752*560", "1:1": "640*640", "3:4": "560*752", "9:16": "480*854", "21:9": "992*432" },
  "720P": { "16:9": "1280*720", "4:3": "1112*834", "1:1": "960*960", "3:4": "834*1112", "9:16": "720*1280", "21:9": "1470*630" },
  "1080P": { "16:9": "1920*1080", "4:3": "1664*1248", "1:1": "1440*1440", "3:4": "1248*1664", "9:16": "1080*1920", "21:9": "2206*946" },
};

function object(value, name) {
  if (value == null) return {};
  if (typeof value !== "object" || Array.isArray(value)) throw new Error(name + " must be an object");
  return value;
}

function resolution(value) {
  const text = String(value).toUpperCase();
  return text.endsWith("P") ? text : text + "P";
}

function convert(ctx) {
  const req = object(ctx.requestBody, "requestBody");
  if (req.auto_duration !== undefined && typeof req.auto_duration !== "boolean") throw new Error("auto_duration must be a boolean");
  const model = ctx.upstreamModel || ctx.model || req.model;
  if (!meta.models.includes(model)) throw new Error("unsupported HappyWan model: " + model);
  const metadata = object(req.metadata, "metadata");
  if (metadata.model !== undefined && metadata.model !== model) throw new Error("can't change model with metadata");
  const input = Object.assign({}, object(metadata.input, "metadata.input"));
  if (input.prompt === undefined && req.prompt !== undefined) input.prompt = req.prompt;
  if (input.media === undefined && req.media !== undefined) input.media = req.media;
  if (input.media !== undefined && !Array.isArray(input.media)) throw new Error("media must be an array");
  if (req.images !== undefined && !Array.isArray(req.images)) throw new Error("images must be an array");
  if (req.images && req.images.length > 2) throw new Error("images accepts first and last frames; use media for reference images");
  if (input.media === undefined) {
    input.media = [];
    const first = req.first_frame_url ?? req.image ?? req.input_reference ?? (req.images || [])[0];
    const last = req.last_frame_url ?? (req.images || [])[1];
    if (first !== undefined) input.media.push({ type: "first_frame", url: first });
    if (last !== undefined) input.media.push({ type: "last_frame", url: last });
  }
  for (const key of Object.keys(input)) if (!["prompt", "media"].includes(key)) throw new Error("unsupported input field: " + key);
  if (input.prompt !== undefined && typeof input.prompt !== "string") throw new Error("prompt must be a string");
  if (typeof input.prompt === "string" && Array.from(input.prompt).length > 25000) throw new Error("prompt exceeds 25000 characters");
  if (!(input.prompt || "").trim() && !input.media.length) throw new Error("prompt or media is required");
  const counts = {};
  const limits = { first_frame: 1, last_frame: 1, reference_image: 50, reference_video: 10, reference_audio: 10 };
  for (const media of input.media) {
    if (!media || !Object.prototype.hasOwnProperty.call(limits, media.type) || typeof media.url !== "string" || !media.url.trim()) throw new Error("invalid media type or url");
    const dataURL = media.type === "reference_audio" ? /^data:audio\/[^;]+;base64,/i : /^data:image\/[^;]+;base64,/i;
    if (!/^(https?:\/\/|oss:\/\/)/i.test(media.url) && (media.type === "reference_video" || !dataURL.test(media.url))) throw new Error("unsupported media URL");
    counts[media.type] = (counts[media.type] || 0) + 1;
    if (counts[media.type] > limits[media.type]) throw new Error("too many media entries for " + media.type);
  }
  const frames = counts.first_frame || counts.last_frame;
  const references = counts.reference_image || counts.reference_video || counts.reference_audio;
  if (frames && references) throw new Error("first/last frames cannot be combined with reference media");
  const parameters = {};
  for (const key of PARAMETER_KEYS) if (req[key] !== undefined) parameters[key] = req[key];
  const nativeParameters = object(metadata.parameters, "metadata.parameters");
  for (const key of Object.keys(nativeParameters)) {
    if (!PARAMETER_KEYS.includes(key)) throw new Error("unsupported HappyWan parameter: " + key);
    parameters[key] = nativeParameters[key];
  }
  for (const key of ["seed", "prompt_extend", "shot_type", "negative_prompt", "n"]) if (req[key] !== undefined) throw new Error("unsupported HappyWan parameter: " + key);
  let sizeResolution, sizeRatio;
  if (req.size !== undefined) {
    const size = String(req.size).replace(/x/i, "*");
    if (!size.includes("*")) sizeResolution = resolution(size);
    else {
      for (const tier of Object.keys(PIXEL_SIZES)) for (const ratio of Object.keys(PIXEL_SIZES[tier])) {
        if (PIXEL_SIZES[tier][ratio] === size) { sizeResolution = tier; sizeRatio = ratio; }
      }
      if (!sizeResolution) throw new Error("unsupported HappyWan size");
    }
  }
  parameters.resolution = resolution(parameters.resolution ?? sizeResolution ?? "1080P");
  if (!Object.prototype.hasOwnProperty.call(PIXEL_SIZES, parameters.resolution)) throw new Error("resolution must be 480P, 720P or 1080P");
  parameters.ratio = parameters.ratio ?? sizeRatio ?? "adaptive";
  if (!["adaptive", "21:9", "16:9", "4:3", "1:1", "3:4", "9:16"].includes(parameters.ratio)) throw new Error("invalid HappyWan ratio");
  const rawDuration = parameters.duration ?? (req.auto_duration === true ? -1 : req.seconds) ?? -1;
  if (req.auto_duration === true && parameters.duration !== undefined && Number(parameters.duration) !== -1) throw new Error("auto_duration cannot be combined with a fixed duration");
  if (!["number", "string"].includes(typeof rawDuration) || String(rawDuration).trim() === "") throw new Error("duration must be a number");
  parameters.duration = Number(rawDuration);
  if (parameters.duration !== -1 && (!Number.isInteger(parameters.duration) || parameters.duration < 2 || parameters.duration > 45)) throw new Error("duration must be -1 or an integer between 2 and 45");
  for (const key of ["audio", "return_last_frame", "watermark"]) if (parameters[key] !== undefined && typeof parameters[key] !== "boolean") throw new Error(key + " must be a boolean");
  if (parameters.output_format !== undefined && !["mp4", "mov"].includes(parameters.output_format)) throw new Error("output_format must be mp4 or mov");
  parameters.reference_task_type = parameters.reference_task_type ?? "auto";
  const taskType = parameters.reference_task_type;
  if (!["auto", "reference", "edit", "extend"].includes(taskType)) throw new Error("invalid reference_task_type");
  if (!references && taskType !== "auto") throw new Error("text and frame generation require reference_task_type auto");
  if (taskType === "edit" && (!counts.reference_video || parameters.ratio !== "adaptive" || parameters.duration !== -1)) throw new Error("edit requires reference video, adaptive ratio and duration -1");
  if (taskType === "extend" && (parameters.ratio !== "adaptive" || !counts.reference_video || counts.reference_audio || counts.reference_image)) throw new Error("extend requires adaptive ratio and video-only reference media");
  if (!input.media.length) delete input.media;
  return { model: model, input: input, parameters: parameters };
}

export function buildSubmitRequest(ctx) {
  const body = convert(ctx);
  return { url: ctx.baseUrl.replace(/\/$/, "") + "/api/v1/services/aigc/video-generation/video-synthesis", method: "POST",
    headers: { Authorization: "Bearer " + ctx.apiKey, "Content-Type": "application/json", "X-DashScope-Async": "enable" },
    body: body, action: body.input.media ? "image_to_video" : "text_to_video" };
}

export function extractUsage(ctx) {
  const body = convert(ctx);
  // Reserve documented ceilings, not client-claimed reference durations. Actual
  // input/output durations settle separately because prime's prices differ.
  return { input_seconds: (body.input.media || []).some(function (m) { return m.type === "reference_video"; }) ? 45 : 0,
    output_seconds: body.parameters.duration === -1 ? 45 : body.parameters.duration, resolution: body.parameters.resolution };
}

export function parseSubmitResponse(ctx, response) {
  const body = response.body || {};
  if (body.code) throw new Error(body.code + ": " + (body.message || ""));
  const output = body.output || {};
  if (typeof output.task_id !== "string" || !output.task_id) throw new Error("task_id is empty");
  return { taskId: output.task_id, taskData: body, state: { hasInputVideo: (convert(ctx).input.media || []).some(function (m) { return m.type === "reference_video"; }) } };
}

export function buildQueryRequest(ctx) {
  return { url: ctx.baseUrl.replace(/\/$/, "") + "/api/v1/tasks/" + encodeURIComponent(ctx.taskId), method: "GET", headers: { Authorization: "Bearer " + ctx.apiKey } };
}

export function parseTaskResult(ctx, body) {
  const output = body.output || {};
  if (output.task_status === "PENDING") return { status: "QUEUED" };
  if (output.task_status === "RUNNING") return { status: "IN_PROGRESS" };
  if (output.task_status === "SUCCEEDED") {
    // Missing success evidence is not proof of a failed generation/refund.
    if (typeof output.video_url !== "string" || !/^https?:\/\//i.test(output.video_url)) return { status: "UNKNOWN", reason: "successful task is missing video_url" };
    return { status: "SUCCESS", url: output.video_url };
  }
  if (["FAILED", "CANCELED"].includes(output.task_status)) return { status: "FAILURE", reason: output.message || body.message || output.code || body.code || "task failed" };
  return { status: "UNKNOWN", reason: body.message || "unrecognized HappyWan task status: " + String(output.task_status || "") };
}

export function extractUsageOnComplete(ctx, result, body) {
  const usage = (body || {}).usage || {};
  const input = usage.input_video_duration ?? ((ctx.state || {}).hasInputVideo === false ? 0 : undefined);
  const output = usage.output_video_duration ?? (typeof input === "number" && typeof usage.duration === "number" ? usage.duration - input : undefined);
  // Reject the whole update when partial evidence cannot establish both sides.
  if (input === undefined || output === undefined) throw new Error("HappyWan completion is missing separate video usage");
  if (typeof input !== "number" || !Number.isFinite(input) || input < 0 || input > 45 || typeof output !== "number" || !Number.isFinite(output) || output < 0 || output > 45) throw new Error("invalid HappyWan video usage");
  if (usage.duration !== undefined && (typeof usage.duration !== "number" || !Number.isFinite(usage.duration) || Math.abs(usage.duration - input - output) > 0.01)) throw new Error("inconsistent HappyWan total duration");
  const facts = { input_seconds: input, output_seconds: output };
  if (usage.SR !== undefined) {
    facts.resolution = resolution(usage.SR);
    if (!Object.prototype.hasOwnProperty.call(PIXEL_SIZES, facts.resolution)) throw new Error("invalid HappyWan usage resolution");
  }
  return facts;
}

export function listArtifacts(task) {
  return task.status === "SUCCESS" && ((task.data || {}).output || {}).video_url ? [{ key: "video", type: "video" }] : [];
}

export function buildContentRequest(ctx) {
  const url = ((ctx.data || {}).output || {}).video_url;
  if (ctx.artifactKey !== "video" || !url) throw new Error("artifact_not_found");
  return { url: url, method: ctx.clientRequest.method, credentialless: true };
}

function decode(ctx, nativeRequest) {
  const body = ctx.body || {};
  let value;
  if (body.kind === "json") value = object(body.value, "request body");
  else if (!nativeRequest && body.kind === "multipart") {
    if ((body.files || []).length) throw new Error("HappyWan requires media URLs");
    value = {};
    for (const key of Object.keys(body.fields || {})) {
      const values = body.fields[key];
      if (key === "images") { value.images = values; continue; }
      if (values.length !== 1) throw new Error(key + " must be provided once");
      value[key] = values[0];
      if (["metadata", "media"].includes(key)) value[key] = JSON.parse(values[0]);
      if (["audio", "return_last_frame", "watermark", "auto_duration"].includes(key)) {
        if (!["true", "false"].includes(values[0])) throw new Error(key + " must be true or false");
        value[key] = values[0] === "true";
      }
    }
  } else throw new Error("JSON or URL-based multipart body required");
  const req = Object.assign({}, value, { model: ctx.model || value.model });
  if (nativeRequest) req.metadata = { input: object(value.input, "input"), parameters: object(value.parameters, "parameters") };
  const metadata = object(req.metadata, "metadata");
  const parameters = Object.assign({}, object(metadata.parameters, "metadata.parameters"));
  if (req.metadata !== undefined) req.metadata = Object.assign({}, metadata, { parameters: parameters });
  const duration = parameters.duration ?? req.duration ?? req.seconds ?? -1;
  if (req.auto_duration !== undefined && typeof req.auto_duration !== "boolean") throw new Error("auto_duration must be a boolean");
  if (req.auto_duration === true && Number(duration) !== -1) throw new Error("auto_duration cannot be combined with a fixed duration");
  if (Number(duration) === -1 || req.auto_duration === true) {
    req.auto_duration = true;
    delete req.seconds; delete req.duration; delete parameters.duration;
  } else {
    if (req.seconds !== undefined) req.seconds = Number(req.seconds);
    if (req.duration !== undefined) req.duration = Number(req.duration);
  }
  if (req.resolution !== undefined) req.resolution = resolution(req.resolution);
  if (parameters.resolution !== undefined) parameters.resolution = resolution(parameters.resolution);
  // Aliases are validated after channel selection, when upstreamModel is known.
  if (meta.models.includes(ctx.upstreamModel || req.model)) convert({ model: req.model, upstreamModel: ctx.upstreamModel, requestBody: req });
  const media = (metadata.input || {}).media || req.media;
  return { kind: "submit", model: req.model, requestBody: req, action: ((media && media.length) || req.image || (req.images && req.images.length) || req.input_reference || req.last_frame_url || req.first_frame_url) ? "image_to_video" : "text_to_video" };
}

export const protocols = { openai_video: {
  decodeRequest: function (ctx) { return decode(ctx, false); },
  render: function (ctx, task) {
    const output = ((task.data || {}).output || {}), response = {};
    if (output.video_url) response.video_url = output.video_url;
    if (output.last_frame_url) response.last_frame_url = output.last_frame_url;
    if (task.status === "FAILURE") response.error = { code: output.code || "task_failed", message: output.message || task.fail_reason || "task failed" };
    return response;
  },
} };

export const native = {
  createTask: function (ctx) { return decode(ctx, true); },
  taskCreated: function (ctx, task) { return { output: { task_id: task.task_id, task_status: "PENDING" }, request_id: (task.data || {}).request_id || "" }; },
  taskStatus: function (ctx, task) {
    const data = task.data || {};
    return Object.assign({}, data, { output: Object.assign({}, data.output || {}, { task_id: task.task_id }) });
  },
  error: function (ctx, error) { return { code: error.code, message: error.message }; },
};
