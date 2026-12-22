const VIDEO_MODELS = ["ltx-2.3", "flashvsr", "latentsync-1.6"];
const EXTRACT_MODELS = ["mineru-html"];
const TASK_MODELS = VIDEO_MODELS.concat(EXTRACT_MODELS);

const RELAY_IMAGE_MODELS = ["flux3", "minimax-h3-image"];
const RELAY_TTS_MODELS = ["indextts", "indextts-2.5", "voxcpm2"];

const MAX_VIDEO_SECONDS = 30;
const POLL_DELAYS_MS = [1000, 2000, 3000, 5000, 10000];
const MAX_POLL_ATTEMPTS = 30;

const VIDEO_SECONDS_SCHEMA = {
  type: "number",
  unit: "second",
  description: { en: "Video generation unit price", zh: "视频生成单价" },
};

const EXTRACT_COUNT_SCHEMA = {
  type: "number",
  unit: "count",
  unitLabel: { en: "document", zh: "份", "zh-TW": "份" },
  description: { en: "Document extraction unit price", zh: "文档解析单价" },
};

export const meta = {
  apiVersion: 1,
  key: "h100-cluster",
  name: "H100 Media Cluster",
  description: {
    en: "Self-hosted GPU cluster for video, image, TTS, and HTML extraction",
    zh: "自托管 GPU 媒体集群（视频、图像、语音合成与 HTML 解析）",
  },
  version: "1.0.0",
  author: { name: "QuantumNous" },
  baseUrl: "",
  models: TASK_MODELS,
  fetchMode: "per_task",
  protocols: [{ name: "openai_video", models: VIDEO_MODELS }],
  routes: [
    { method: "POST", path: "/v1/extract/html", type: "submit", decode: "createExtract", render: "extractCreated" },
    { method: "GET", path: "/v1/extract/jobs/:task_id", type: "query", render: "extractStatus" },
  ],
  relay: [
    {
      incoming_path: "/v1/images/generations",
      upstream_path: "/v1/jobs/json",
      converter: "plugin",
      models: RELAY_IMAGE_MODELS,
      auth: { type: "header", name: "X-Api-Key", value: "{api_key}" },
    },
    {
      incoming_path: "/v1/images/edits",
      upstream_path: "/v1/jobs/json",
      converter: "plugin",
      models: RELAY_IMAGE_MODELS,
      auth: { type: "header", name: "X-Api-Key", value: "{api_key}" },
    },
    {
      incoming_path: "/v1/audio/speech",
      upstream_path: "/v1/jobs/json",
      converter: "plugin",
      models: RELAY_TTS_MODELS,
      auth: { type: "header", name: "X-Api-Key", value: "{api_key}" },
    },
  ],
  usageSchema: {
    seconds: VIDEO_SECONDS_SCHEMA,
    count: EXTRACT_COUNT_SCHEMA,
  },
  usageProfiles: [
    {
      models: VIDEO_MODELS,
      schema: { seconds: VIDEO_SECONDS_SCHEMA },
    },
    {
      models: EXTRACT_MODELS,
      schema: { count: EXTRACT_COUNT_SCHEMA },
    },
  ],
};

const H100_LTX_RESOLUTION_DIMENSIONS = {
  "480p": { width: 768, height: 512 },
  "540p": { width: 768, height: 512 },
  "720p": { width: 1280, height: 704 },
  "1080p": { width: 1920, height: 1088 },
};

const H100_ASPECT_RATIO_DIMENSIONS = {
  "1:1": { width: 1024, height: 1024 },
  "16:9": { width: 1792, height: 1024 },
  "9:16": { width: 1024, height: 1792 },
  "3:2": { width: 1536, height: 1024 },
  "2:3": { width: 1024, height: 1536 },
  "4:3": { width: 1024, height: 768 },
  "3:4": { width: 768, height: 1024 },
  "21:9": { width: 1792, height: 768 },
};

const H3IMAGE_ALLOWED_QUALITIES = ["lossless", "exact", "auto", "extra-high"];

const H100_TTS_VOICE_ALIAS_MAP = {
  alloy: "zh_female_intellectual",
  echo: "zh_male_breaking_news",
  fable: "zh_female_morning_anchor",
  onyx: "zh_male_tech",
  nova: "zh_female_gossip",
  shimmer: "zh_female_intellectual",
  zh_male_broadcaster: "zh_male_breaking_news",
  zh_female_youthful: "zh_female_morning_anchor",
  zh_male_deep: "zh_male_sports",
  zh_female_warm: "zh_female_gossip",
  zh_female_soothing: "zh_female_intellectual",
  zh_male_podcast: "zh_male_standup",
  en_female_narrative: "en_female_documentary",
  en_male_podcast: "en_male_standup",
};

const VALID_EXTRACT_OUTPUT_FORMATS = ["none", "mm_md", "md", "plain_md", "json", "txt"];
const VALID_EXTRACT_FALLBACKS = ["trafilatura", "bypass", "empty"];
const VALID_EXTRACT_PROMPT_VERSIONS = ["v0", "v1", "v2", "compact", "short_compact"];
const VALID_EXTRACT_RESPONSE_FORMATS = ["compact", "json"];
const VALID_EXTRACT_LANGUAGES = ["en", "zh"];

function trimmed(value) {
  return typeof value === "string" ? value.trim() : "";
}

function plainObject(value) {
  return value && typeof value === "object" && !Array.isArray(value) ? value : null;
}

function isEmptyField(value) {
  return value === undefined || value === null || (typeof value === "string" && value.trim() === "");
}

function parseStrictNumber(value, fieldName) {
  if (typeof value === "number") {
    if (!Number.isFinite(value)) throw new Error("Parameter '" + fieldName + "' must be a finite number");
    return value;
  }
  if (typeof value === "string") {
    const s = value.trim();
    if (!s) throw new Error("Parameter '" + fieldName + "' must be a finite number");
    const n = Number(s);
    if (!Number.isFinite(n)) throw new Error("Parameter '" + fieldName + "' must be a finite number");
    return n;
  }
  throw new Error("Parameter '" + fieldName + "' must be a finite number");
}

function parseStrictInteger(value, fieldName) {
  const n = parseStrictNumber(value, fieldName);
  if (!Number.isInteger(n)) throw new Error("Parameter '" + fieldName + "' must be an integer");
  return n;
}

function parseStrictBoolean(value, fieldName) {
  if (typeof value === "boolean") return value;
  if (typeof value === "string") {
    const lower = value.trim().toLowerCase();
    if (lower === "true") return true;
    if (lower === "false") return false;
  }
  throw new Error("Parameter '" + fieldName + "' must be a boolean");
}

function isZipPayload(contentType, b64, rawBody) {
  const ct = trimmed(contentType).toLowerCase();
  if (ct.includes("application/zip") || ct.includes("application/x-zip")) {
    return true;
  }
  // PK\x03\x04 (0x50 0x4B 0x03 0x04) in standard base64 starts with "UEsDB" + [A-P].
  if (b64 && /^UEsDB[A-P]/.test(b64)) {
    return true;
  }
  if (typeof rawBody === "string" && rawBody.startsWith("PK\x03\x04")) {
    return true;
  }
  return false;
}

function normalizeBaseUrl(baseUrl) {
  const s = trimmed(baseUrl || meta.baseUrl).replace(/\/+$/, "");
  if (!s) throw new Error("channel baseUrl is required");
  return s;
}

function isBlockedIPv4Octets(a, b, c) {
  if (a === 0 || a === 10 || a === 127) return true;
  if (a === 100 && b >= 64 && b <= 127) return true;
  if (a === 169 && b === 254) return true;
  if (a === 172 && b >= 16 && b <= 31) return true;
  if (a === 192 && b === 0 && c === 0) return true;
  if (a === 192 && b === 168) return true;
  if (a === 198 && (b === 18 || b === 19)) return true;
  if (a >= 224) return true;
  return false;
}

function parseIPv4Literal(host) {
  const parts = host.split(".");
  if (parts.length !== 4) return null;
  const octets = [];
  for (const part of parts) {
    if (!/^\d{1,3}$/.test(part)) return null;
    if (part.length > 1 && part.charAt(0) === "0") return null;
    const n = Number(part);
    if (!Number.isInteger(n) || n < 0 || n > 255) return null;
    octets.push(n);
  }
  return octets;
}

function isNumericHostNotation(host) {
  // Reject alternative numeric IP encodings: single integer/hex, < 4 dot-separated numeric parts
  // (e.g. 127.1, 10.1, 169.254.43518, 2130706433), and octal/hex dotted forms (e.g. 0177.0.0.1).
  if (/^(?:0x[0-9a-f]+|\d+)$/i.test(host)) return true;
  const parts = host.split(".");
  if (
    parts.length >= 2 &&
    parts.length <= 4 &&
    parts.every(function (p) {
      return /^(?:0x[0-9a-f]+|\d+)$/i.test(p);
    })
  ) {
    if (parts.length < 4) return true;
    return parts.some(function (p) {
      return /^0x/i.test(p) || (p.length > 1 && p.charAt(0) === "0");
    });
  }
  return false;
}

function parseIPv6Side(side, allowEmbeddedV4) {
  if (!side) return [];
  const tokens = side.split(":");
  const groups = [];
  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i];
    if (!tok) return null;
    if (allowEmbeddedV4 && i === tokens.length - 1 && tok.indexOf(".") >= 0) {
      const octets = parseIPv4Literal(tok);
      if (!octets) return null;
      groups.push((octets[0] << 8) | octets[1]);
      groups.push((octets[2] << 8) | octets[3]);
      continue;
    }
    if (!/^[0-9a-f]{1,4}$/i.test(tok)) return null;
    groups.push(parseInt(tok, 16));
  }
  return groups;
}

function parseIPv6Groups(host) {
  if (!host || host.indexOf("%") >= 0) return null;
  if ((host.startsWith(":") && !host.startsWith("::")) || (host.endsWith(":") && !host.endsWith("::"))) {
    return null;
  }
  const halves = host.split("::");
  if (halves.length > 2) return null;
  if (halves.length === 1) {
    const groups = parseIPv6Side(halves[0], true);
    if (!groups || groups.length !== 8) return null;
    return groups;
  }
  const left = parseIPv6Side(halves[0], false);
  const right = parseIPv6Side(halves[1], true);
  if (!left || !right) return null;
  const missing = 8 - left.length - right.length;
  if (missing < 1) return null;
  const groups = left.slice();
  for (let i = 0; i < missing; i++) groups.push(0);
  for (let i = 0; i < right.length; i++) groups.push(right[i]);
  return groups;
}

function isBlockedIPv6Literal(host) {
  const g = parseIPv6Groups(host.toLowerCase());
  if (!g) return true;
  // Unspecified (::), loopback (::1), and deprecated IPv4-compatible (::/96, e.g. ::127.0.0.1)
  if (g[0] === 0 && g[1] === 0 && g[2] === 0 && g[3] === 0 && g[4] === 0 && g[5] === 0) {
    return true;
  }
  // IPv4-mapped (::ffff:0:0/96)
  if (g[0] === 0 && g[1] === 0 && g[2] === 0 && g[3] === 0 && g[4] === 0 && g[5] === 0xffff) {
    return isBlockedIPv4Octets(g[6] >> 8, g[6] & 0xff, g[7] >> 8);
  }
  // IPv4-translated (::ffff:0:0:0/96)
  if (g[0] === 0 && g[1] === 0 && g[2] === 0 && g[3] === 0 && g[4] === 0xffff && g[5] === 0) {
    return isBlockedIPv4Octets(g[6] >> 8, g[6] & 0xff, g[7] >> 8);
  }
  // NAT64 well-known prefix (64:ff9b::/96) and local-use (64:ff9b:1::/48)
  if (g[0] === 0x0064 && g[1] === 0xff9b) {
    if (g[2] === 0x0001) return true;
    if (g[2] === 0 && g[3] === 0 && g[4] === 0 && g[5] === 0) {
      return isBlockedIPv4Octets(g[6] >> 8, g[6] & 0xff, g[7] >> 8);
    }
  }
  // Discard prefix (100::/64)
  if (g[0] === 0x0100 && g[1] === 0 && g[2] === 0 && g[3] === 0) return true;
  // 6to4 (2002::/16) — check embedded IPv4 in groups 1..2
  if (g[0] === 0x2002) {
    return isBlockedIPv4Octets(g[1] >> 8, g[1] & 0xff, g[2] >> 8);
  }
  // Teredo (2001:0000::/32), benchmarking (2001:0002::/48), documentation (2001:db8::/32)
  if (g[0] === 0x2001 && (g[1] === 0 || g[1] === 0x0db8 || (g[1] === 0x0002 && g[2] === 0))) return true;
  // ULA (fc00::/7)
  if ((g[0] & 0xfe00) === 0xfc00) return true;
  // Link-local (fe80::/10) and deprecated site-local (fec0::/10)
  if ((g[0] & 0xffc0) === 0xfe80 || (g[0] & 0xffc0) === 0xfec0) return true;
  // Multicast (ff00::/8)
  if ((g[0] & 0xff00) === 0xff00) return true;
  return false;
}

/**
 * Validates that a client-supplied media/source URL uses http(s) without embedded
 * credentials and does not target loopback, link-local, RFC1918, CGNAT, ULA, or
 * internal hostnames. Never applied to channel ctx.baseUrl.
 */
function assertSafeMediaUrl(rawUrl, fieldName) {
  if (typeof rawUrl !== "string" || rawUrl.includes("\\")) {
    throw new Error(fieldName + " must be a valid HTTP(S) URL");
  }
  for (let i = 0; i < rawUrl.length; i++) {
    const code = rawUrl.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) throw new Error(fieldName + " must be a valid HTTP(S) URL");
  }
  const s = rawUrl.trim();
  if (!s || /\s/.test(s)) throw new Error(fieldName + " must be a valid HTTP(S) URL");
  const match = /^(https?):\/\/([^/?#\s\\]+)(?:[/?#]|$)/i.exec(s);
  if (!match) throw new Error(fieldName + " must use http or https scheme");
  const authority = match[2];
  if (authority.indexOf("@") >= 0) {
    throw new Error(fieldName + " must not contain embedded credentials");
  }
  let host = authority.toLowerCase();
  let isBracketedV6 = false;
  if (host.charAt(0) === "[") {
    const close = host.indexOf("]");
    if (close < 0) throw new Error(fieldName + " must be a valid HTTP(S) URL");
    const rest = host.slice(close + 1);
    if (rest) {
      if (!rest.startsWith(":")) throw new Error(fieldName + " must be a valid HTTP(S) URL");
      const portStr = rest.slice(1);
      const portNum = Number(portStr);
      if (!/^\d{1,5}$/.test(portStr) || !Number.isInteger(portNum) || portNum < 1 || portNum > 65535) {
        throw new Error(fieldName + " must be a valid HTTP(S) URL");
      }
    }
    host = host.slice(1, close);
    isBracketedV6 = true;
  } else {
    if (host.indexOf("[") >= 0 || host.indexOf("]") >= 0) {
      throw new Error(fieldName + " must be a valid HTTP(S) URL");
    }
    const colon = host.lastIndexOf(":");
    if (colon >= 0) {
      if (host.indexOf(":") !== colon) {
        throw new Error(fieldName + " must be a valid HTTP(S) URL");
      }
      const portStr = host.slice(colon + 1);
      const portNum = Number(portStr);
      if (!/^\d{1,5}$/.test(portStr) || !Number.isInteger(portNum) || portNum < 1 || portNum > 65535) {
        throw new Error(fieldName + " must be a valid HTTP(S) URL");
      }
      host = host.slice(0, colon);
    }
  }
  if (host.indexOf("%") >= 0) {
    throw new Error(fieldName + " targets a disallowed or private network address");
  }
  if (host.endsWith(".")) host = host.slice(0, -1);
  if (
    !host ||
    host === "localhost" ||
    host.endsWith(".localhost") ||
    host === "local" ||
    host.endsWith(".local") ||
    host === "internal" ||
    host.endsWith(".internal")
  ) {
    throw new Error(fieldName + " targets a disallowed or private network address");
  }
  if (isBracketedV6 || host.indexOf(":") >= 0) {
    if (isBlockedIPv6Literal(host)) {
      throw new Error(fieldName + " targets a disallowed or private network address");
    }
    return s;
  }
  if (isNumericHostNotation(host)) {
    throw new Error(fieldName + " targets a disallowed or private network address");
  }
  const octets = parseIPv4Literal(host);
  if (octets) {
    if (isBlockedIPv4Octets(octets[0], octets[1], octets[2])) {
      throw new Error(fieldName + " targets a disallowed or private network address");
    }
    return s;
  }
  if (!/^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+$/.test(host)) {
    throw new Error(fieldName + " targets a disallowed or private network address");
  }
  return s;
}

function parsePixelSize(rawSize) {
  const match = /^(\d+)\s*[xX*×]\s*(\d+)$/.exec(trimmed(rawSize));
  if (!match) return null;
  const width = Number(match[1]);
  const height = Number(match[2]);
  if (!Number.isInteger(width) || !Number.isInteger(height) || width <= 0 || height <= 0) return null;
  return { width: width, height: height };
}

function resolveAspectRatio(rawRatio) {
  if (typeof rawRatio !== "string") return null;
  const normalized = rawRatio.trim().replace(/[/-]/g, ":");
  return H100_ASPECT_RATIO_DIMENSIONS[normalized] || null;
}

function resolveLtxDimensionsFromResolution(rawResolution, rawAspectRatio) {
  const preset = H100_LTX_RESOLUTION_DIMENSIONS[trimmed(rawResolution).toLowerCase()];
  if (!preset) return null;
  if (typeof rawAspectRatio === "string") {
    const ratioMatch = /^(\d+(?:\.\d+)?)\s*[:/xX-]\s*(\d+(?:\.\d+)?)$/.exec(rawAspectRatio.trim());
    if (ratioMatch && Number(ratioMatch[1]) < Number(ratioMatch[2])) {
      return { width: preset.height, height: preset.width };
    }
  }
  return { width: preset.width, height: preset.height };
}

function resolveTtsVoiceId(rawVoice) {
  const lower = rawVoice.toLowerCase();
  return Object.prototype.hasOwnProperty.call(H100_TTS_VOICE_ALIAS_MAP, lower) ? H100_TTS_VOICE_ALIAS_MAP[lower] : rawVoice;
}

function scrubClusterBranding(raw, fallback) {
  const s = trimmed(raw);
  if (!s) return fallback;
  const cleaned = s.replace(/\b(?:h100(?:[-_\s]*cluster)?(?:\s+mineru)?|mineru)\b/gi, "upstream").trim();
  return cleaned || fallback;
}

function getHeaderCI(headers, name) {
  const obj = plainObject(headers);
  if (!obj) return "";
  const lower = name.toLowerCase();
  for (const key of Object.keys(obj)) {
    if (key.toLowerCase() === lower) return String(obj[key] || "");
  }
  return "";
}

function parseJsonBody(raw) {
  if (plainObject(raw)) return raw;
  if (typeof raw === "string" && raw.trim()) {
    try {
      return plainObject(JSON.parse(raw));
    } catch (e) {
      return null;
    }
  }
  return null;
}

function readRelayInput(req) {
  if (req && req.form) {
    const fields = {};
    const rawFields = plainObject(req.form.fields) || {};
    for (const key of Object.keys(rawFields)) {
      const val = rawFields[key];
      fields[key] = Array.isArray(val) ? val[0] : val;
    }
    const rawFiles = Array.isArray(req.form.files) ? req.form.files : [];
    const seenByField = {};
    const files = rawFiles.map(function (file) {
      if (!file || typeof file.field !== "string") return file;
      const idx = seenByField[file.field] || 0;
      seenByField[file.field] = idx + 1;
      const fromRef = idx === 0 ? file.field : file.field + "#" + idx;
      return Object.assign({}, file, { from: fromRef });
    });
    return { isForm: true, body: fields, files: files };
  }
  const body = parseJsonBody(req && req.body) || {};
  return { isForm: false, body: body, files: [] };
}

function findRelayFiles(files, names) {
  const matched = [];
  for (const file of files) {
    if (!file || typeof file.field !== "string") continue;
    const baseField = file.field.replace(/\[\d*\]$/, "");
    if (names.includes(file.field) || names.includes(baseField)) {
      matched.push(file);
    }
  }
  return matched;
}

function convertImageRelayRequest(modelName, input) {
  const rawReq = input.body;
  const lowerModel = modelName.toLowerCase();
  const isH3Image = /(h3[-_]?image|h3[-_]?img|minimax[-_.]?h3[-_.]?image)/i.test(lowerModel);
  const service = isH3Image ? "h3image" : "flux3";
  const params = {};

  if (isH3Image) {
    const forbiddenKeys = ["negative_prompt", "mask", "num_frames", "enable_teacache", "enable_cache_dit", "enable_spectrum", "skip_softmax_params"];
    for (const forbidden of forbiddenKeys) {
      if (rawReq[forbidden] !== undefined && rawReq[forbidden] !== null) {
        throw new Error("Model does not support parameter '" + forbidden + "'");
      }
    }
    params.prompt = typeof rawReq.prompt === "string" ? rawReq.prompt : "";
    if (!trimmed(params.prompt)) throw new Error("prompt is required");

    if (!isEmptyField(rawReq.n)) {
      const nVal = parseStrictInteger(rawReq.n, "n");
      if (nVal !== 1) {
        throw new Error("Parameter 'n' must be 1 for this model");
      }
      params.n = 1;
    }

    const intKeys = ["width", "height", "min_generation_area", "max_sequence_length", "output_quality", "output_compression"];
    for (const key of intKeys) {
      if (!isEmptyField(rawReq[key])) {
        params[key] = parseStrictInteger(rawReq[key], key);
      }
    }
    const floatKeys = ["guidance_scale", "true_cfg_scale", "flow_shift"];
    for (const key of floatKeys) {
      if (!isEmptyField(rawReq[key])) {
        params[key] = parseStrictNumber(rawReq[key], key);
      }
    }
    const stringKeys = ["generator_device", "task_type", "output_format", "style", "background", "user"];
    for (const key of stringKeys) {
      if (!isEmptyField(rawReq[key])) {
        params[key] = typeof rawReq[key] === "string" ? rawReq[key].trim() : rawReq[key];
      }
    }

    const hasExplicitWH = params.width !== undefined && params.height !== undefined;
    if (typeof rawReq.size === "string" && rawReq.size.trim()) {
      const s = rawReq.size.trim();
      if (s.toLowerCase() !== "auto") {
        const px = parsePixelSize(s);
        if (px) {
          params.size = px.width + "x" + px.height;
        } else {
          const ratioDims = resolveAspectRatio(s);
          if (!ratioDims) throw new Error("Unsupported size '" + s + "' for this model");
          if (!hasExplicitWH) params.size = ratioDims.width + "x" + ratioDims.height;
        }
      }
    } else if (!hasExplicitWH) {
      const imgCfg = plainObject(rawReq.image_config);
      const ratioInput = rawReq.aspect_ratio || rawReq.ratio || (imgCfg && imgCfg.aspect_ratio);
      if (typeof ratioInput === "string" && ratioInput.trim() && ratioInput.trim().toLowerCase() !== "auto") {
        const ratioDims = resolveAspectRatio(ratioInput.trim());
        if (!ratioDims) throw new Error("Unsupported aspect_ratio '" + ratioInput.trim() + "' for this model");
        params.size = ratioDims.width + "x" + ratioDims.height;
      }
    }

    if (!isEmptyField(rawReq.seed)) {
      if (Array.isArray(rawReq.seed)) {
        if (
          rawReq.seed.some(function (s) {
            return typeof s !== "number" || !Number.isInteger(s) || s < 0;
          })
        ) {
          throw new Error("Parameter 'seed' array must contain non-negative integers");
        }
        params.seed = rawReq.seed;
      } else {
        const seedNum = parseStrictInteger(rawReq.seed, "seed");
        if (seedNum < -1) {
          throw new Error("Parameter 'seed' must be -1 or a non-negative integer");
        }
        if (seedNum >= 0) params.seed = seedNum;
      }
    }

    if (!isEmptyField(rawReq.num_inference_steps)) {
      const steps = parseStrictInteger(rawReq.num_inference_steps, "num_inference_steps");
      if (steps < 4 || steps > 12) {
        throw new Error("Parameter 'num_inference_steps' must be an integer between 4 and 12");
      }
      params.num_inference_steps = steps;
    }

    if (!isEmptyField(rawReq.quality)) {
      const q = trimmed(rawReq.quality).toLowerCase();
      if (q) {
        if (!H3IMAGE_ALLOWED_QUALITIES.includes(q)) {
          throw new Error("Unsupported quality '" + q + "'; expected one of: lossless, exact, auto, extra-high");
        }
        params.quality = q;
      }
    }

    if (!isEmptyField(rawReq.enhance_prompt)) {
      const enhance = parseStrictBoolean(rawReq.enhance_prompt, "enhance_prompt");
      if (enhance) {
        throw new Error("Parameter 'enhance_prompt' must be false for this model");
      }
      params.enhance_prompt = false;
    }

    const uploadedFiles = findRelayFiles(input.files, ["image", "input_image"]);
    const normalizedImageUrl =
      rawReq.image_url !== undefined && rawReq.image_url !== null
        ? rawReq.image_url
        : typeof rawReq.image === "string" && /^https?:\/\//i.test(rawReq.image)
          ? rawReq.image
          : undefined;
    const normalizedImageBase64 =
      rawReq.image_base64 !== undefined && rawReq.image_base64 !== null
        ? rawReq.image_base64
        : typeof rawReq.image === "string" && rawReq.image && !/^https?:\/\//i.test(rawReq.image)
          ? rawReq.image
          : undefined;

    const sources = [];
    if (uploadedFiles.length > 0) sources.push("file:image");
    if (normalizedImageUrl !== undefined) sources.push("image_url");
    if (rawReq.image_urls !== undefined && rawReq.image_urls !== null) sources.push("image_urls");
    if (normalizedImageBase64 !== undefined) sources.push("image_base64");
    if (rawReq.images_base64 !== undefined && rawReq.images_base64 !== null) sources.push("images_base64");
    if (sources.length > 1) {
      throw new Error("Model accepts at most one image input source, received multiple: " + sources.join(", "));
    }

    if (normalizedImageUrl !== undefined) params.image_url = assertSafeMediaUrl(normalizedImageUrl, "image_url");
    if (rawReq.image_urls !== undefined && rawReq.image_urls !== null) {
      if (!Array.isArray(rawReq.image_urls)) throw new Error("image_urls must be an array of valid HTTP(S) URLs");
      params.image_urls = rawReq.image_urls.map(function (u) {
        return assertSafeMediaUrl(u, "image_urls");
      });
    }
    if (normalizedImageBase64 !== undefined) params.image_base64 = normalizedImageBase64;
    if (rawReq.images_base64 !== undefined && rawReq.images_base64 !== null) params.images_base64 = rawReq.images_base64;

    if (uploadedFiles.length > 0) {
      const firstFile = uploadedFiles[0];
      return {
        method: "POST",
        path: "/v1/jobs",
        form: {
          fields: { service: service, params: JSON.stringify(params) },
          files: [{ field: "image", from: firstFile.from || firstFile.field }],
        },
        state: { kind: "image", service: service, step: "submit", pollCount: 0 },
      };
    }

    return {
      method: "POST",
      path: "/v1/jobs/json",
      body: { service: service, params: params },
      state: { kind: "image", service: service, step: "submit", pollCount: 0 },
    };
  }

  // flux3
  params.prompt = typeof rawReq.prompt === "string" ? rawReq.prompt : "";
  if (!trimmed(params.prompt)) throw new Error("prompt is required");
  if (!isEmptyField(rawReq.width)) params.width = parseStrictInteger(rawReq.width, "width");
  if (!isEmptyField(rawReq.height)) params.height = parseStrictInteger(rawReq.height, "height");
  if (params.width === undefined || params.height === undefined) {
    const imgCfg = plainObject(rawReq.image_config);
    const parsedDims =
      (typeof rawReq.size === "string" ? parsePixelSize(rawReq.size) || resolveAspectRatio(rawReq.size) : null) ||
      resolveAspectRatio(rawReq.aspect_ratio || rawReq.ratio || (imgCfg && imgCfg.aspect_ratio));
    if (parsedDims) {
      if (params.width === undefined) params.width = parsedDims.width;
      if (params.height === undefined) params.height = parsedDims.height;
    }
  }
  for (const key of ["num_steps", "seed"]) {
    if (!isEmptyField(rawReq[key])) params[key] = parseStrictInteger(rawReq[key], key);
  }
  for (const key of ["guidance", "lora_scale"]) {
    if (!isEmptyField(rawReq[key])) params[key] = parseStrictNumber(rawReq[key], key);
  }
  for (const key of ["match_image_size", "no_pup"]) {
    if (!isEmptyField(rawReq[key])) params[key] = parseStrictBoolean(rawReq[key], key);
  }
  for (const key of ["model_name", "lora_name"]) {
    if (!isEmptyField(rawReq[key])) params[key] = typeof rawReq[key] === "string" ? rawReq[key].trim() : rawReq[key];
  }
  if (!isEmptyField(rawReq.boxes)) {
    if (typeof rawReq.boxes === "string") {
      try {
        params.boxes = JSON.parse(rawReq.boxes);
      } catch (cause) {
        throw new Error("Parameter 'boxes' must be valid JSON", { cause });
      }
    } else {
      params.boxes = rawReq.boxes;
    }
  }
  if (rawReq.image_urls !== undefined && rawReq.image_urls !== null) {
    if (!Array.isArray(rawReq.image_urls)) throw new Error("image_urls must be an array of valid HTTP(S) URLs");
    if (rawReq.image_urls.length > 10) throw new Error("Model supports at most 10 reference images in image_urls");
    params.image_urls = rawReq.image_urls.map(function (u) {
      return assertSafeMediaUrl(u, "image_urls");
    });
  }
  if (rawReq.input_images_base64 !== undefined && rawReq.input_images_base64 !== null) {
    if (Array.isArray(rawReq.input_images_base64) && rawReq.input_images_base64.length > 10) {
      throw new Error("Model supports at most 10 images in input_images_base64");
    }
    params.input_images_base64 = rawReq.input_images_base64;
  }
  if (rawReq.image_url !== undefined && rawReq.image_url !== null && rawReq.image_url !== "") {
    params.image_url = assertSafeMediaUrl(rawReq.image_url, "image_url");
  }
  if (rawReq.image_base64 !== undefined && rawReq.image_base64 !== null && rawReq.image_base64 !== "") {
    params.image_base64 = rawReq.image_base64;
  }

  const uploadedInputImages = findRelayFiles(input.files, ["input_image", "image"]);
  if (uploadedInputImages.length > 0) {
    if (uploadedInputImages.length > 10) throw new Error("Model supports at most 10 uploaded reference images");
    if (params.image_url !== undefined || params.image_urls !== undefined || params.image_base64 !== undefined || params.input_images_base64 !== undefined) {
      throw new Error("Cannot mix uploaded input_image file with URL/base64 params");
    }
    return {
      method: "POST",
      path: "/v1/jobs",
      form: {
        fields: { service: service, params: JSON.stringify(params) },
        files: uploadedInputImages.map(function (file) {
          return { field: "input_image", from: file.from || file.field };
        }),
      },
      state: { kind: "image", service: service, step: "submit", pollCount: 0 },
    };
  }

  return {
    method: "POST",
    path: "/v1/jobs/json",
    body: { service: service, params: params },
    state: { kind: "image", service: service, step: "submit", pollCount: 0 },
  };
}

function convertTtsRelayRequest(modelName, input) {
  const rawReq = input.body;
  const lowerModel = modelName.toLowerCase();
  const isVoxCpm = /voxcpm/i.test(lowerModel);
  const isTts25 = !isVoxCpm && /tts25|indextts[-_.]?2\.?5/i.test(lowerModel);
  const service = isVoxCpm ? "voxcpm" : isTts25 ? "tts25" : "tts";

  const text = trimmed(rawReq.input != null ? rawReq.input : rawReq.text);
  if (!text) throw new Error("input is required");
  const params = { text: text };

  const refAudioFiles = findRelayFiles(input.files, ["ref_audio"]);
  const emoAudioFiles = isVoxCpm ? [] : findRelayFiles(input.files, ["emo_audio"]);
  const promptAudioFiles = isVoxCpm ? findRelayFiles(input.files, ["prompt_audio"]) : [];
  const hasRefAudio = refAudioFiles.length > 0;

  const explicitVoice = trimmed(rawReq.voice) || trimmed(rawReq.voice_id);
  const isClonePlaceholder = explicitVoice.toLowerCase() === "clone";

  if (hasRefAudio) {
    delete params.voice_id;
  } else if (isClonePlaceholder) {
    throw new Error("Voice 'clone' requires reference audio (ref_audio), or specify a valid preset voice ID");
  } else if (explicitVoice) {
    params.voice_id = resolveTtsVoiceId(explicitVoice);
  } else if (!isVoxCpm) {
    params.voice_id = "zh_female_gossip";
  }

  let resolvedFormat = "mp3";
  if (isVoxCpm) {
    const rawControl = trimmed(rawReq.control) || trimmed(rawReq.instructions);
    if (rawControl) params.control = rawControl;
    const rawPromptText = trimmed(rawReq.prompt_text);
    if (Boolean(promptAudioFiles.length > 0) !== Boolean(rawPromptText)) {
      throw new Error("VoxCPM2 requires prompt_audio and prompt_text to be provided together");
    }
    if (rawPromptText) params.prompt_text = rawPromptText;

    for (const key of ["cfg_value", "retry_badcase_ratio_threshold"]) {
      if (!isEmptyField(rawReq[key])) params[key] = parseStrictNumber(rawReq[key], key);
    }
    for (const key of ["inference_timesteps", "min_len", "max_len", "retry_badcase_max_times", "streaming_prefix_len", "seed"]) {
      if (!isEmptyField(rawReq[key])) params[key] = parseStrictInteger(rawReq[key], key);
    }
    for (const key of ["normalize", "denoise", "retry_badcase", "trim_silence_vad"]) {
      if (!isEmptyField(rawReq[key])) params[key] = parseStrictBoolean(rawReq[key], key);
    }
    if (typeof params.min_len === "number" && typeof params.max_len === "number" && params.max_len < params.min_len) {
      throw new Error("max_len must be greater than or equal to min_len");
    }

    const rawOutFmt = rawReq.output_format != null ? rawReq.output_format : rawReq.response_format;
    if (rawOutFmt !== undefined && rawOutFmt !== null && rawOutFmt !== "") {
      const normFmt = trimmed(rawOutFmt).toLowerCase();
      if (normFmt !== "wav" && normFmt !== "mp3") {
        throw new Error("output_format must be 'wav' or 'mp3'");
      }
      params.output_format = normFmt;
      resolvedFormat = normFmt;
    } else {
      resolvedFormat = "wav";
    }
  } else {
    for (const key of ["emo_control_method", "emo_text"]) {
      if (!isEmptyField(rawReq[key])) params[key] = rawReq[key];
    }
    if (!isEmptyField(rawReq.emo_vector)) {
      if (typeof rawReq.emo_vector === "string") {
        try {
          params.emo_vector = JSON.parse(rawReq.emo_vector);
        } catch (cause) {
          throw new Error("Parameter 'emo_vector' must be valid JSON", { cause });
        }
      } else {
        params.emo_vector = rawReq.emo_vector;
      }
    }
    for (const key of ["emo_alpha", "temperature", "top_p", "repetition_penalty", "length_penalty"]) {
      if (!isEmptyField(rawReq[key])) params[key] = parseStrictNumber(rawReq[key], key);
    }
    for (const key of ["max_text_tokens_per_segment", "interval_silence", "top_k", "num_beams", "max_mel_tokens"]) {
      if (!isEmptyField(rawReq[key])) params[key] = parseStrictInteger(rawReq[key], key);
    }
    for (const key of ["use_emo_text", "use_random", "do_sample"]) {
      if (!isEmptyField(rawReq[key])) params[key] = parseStrictBoolean(rawReq[key], key);
    }
    if (isTts25) {
      if (!isEmptyField(rawReq.lang)) params.lang = rawReq.lang;
      const factor = rawReq.duration_factor != null ? rawReq.duration_factor : rawReq.speed;
      if (!isEmptyField(factor)) params.duration_factor = parseStrictNumber(factor, "duration_factor");
    }
    const rawFmt = trimmed(rawReq.response_format || rawReq.output_format).toLowerCase();
    if (rawFmt === "wav" || rawFmt === "mp3") resolvedFormat = rawFmt;
    else resolvedFormat = "wav";
  }

  const formFiles = [];
  if (refAudioFiles.length > 0) formFiles.push({ field: "ref_audio", from: refAudioFiles[0].from || refAudioFiles[0].field });
  if (emoAudioFiles.length > 0) formFiles.push({ field: "emo_audio", from: emoAudioFiles[0].from || emoAudioFiles[0].field });
  if (promptAudioFiles.length > 0) formFiles.push({ field: "prompt_audio", from: promptAudioFiles[0].from || promptAudioFiles[0].field });

  if (formFiles.length > 0) {
    return {
      method: "POST",
      path: "/v1/jobs",
      form: {
        fields: { service: service, params: JSON.stringify(params) },
        files: formFiles,
      },
      state: { kind: "tts", service: service, format: resolvedFormat, step: "submit", pollCount: 0 },
    };
  }

  return {
    method: "POST",
    path: "/v1/jobs/json",
    body: { service: service, params: params },
    state: { kind: "tts", service: service, format: resolvedFormat, step: "submit", pollCount: 0 },
  };
}

export function convertRequest(ctx, req) {
  const path = trimmed((ctx && ctx.path) || (req && req.path));
  const input = readRelayInput(req);
  const modelName = trimmed((req && req.model) || input.body.model);

  if (path === "/v1/audio/speech") {
    return convertTtsRelayRequest(modelName, input);
  }
  if (path === "/v1/images/generations" || path === "/v1/images/edits") {
    return convertImageRelayRequest(modelName, input);
  }
  throw new Error("Unsupported relay endpoint: " + path);
}

export function convertResponse(ctx, res) {
  const status = Number((res && res.status) || 0);
  const st = plainObject(ctx && ctx.state) || {};
  const step = trimmed(st.step) || "submit";
  const kind = trimmed(st.kind) || "image";

  if (status < 200 || status >= 300) {
    const errBody = parseJsonBody(res && res.body);
    const rawMsg =
      (errBody && (trimmed(errBody.detail) || trimmed(errBody.message) || trimmed(errBody.error && errBody.error.message) || trimmed(errBody.error))) ||
      (typeof (res && res.body) === "string" ? res.body.slice(0, 300) : "");
    return {
      error: {
        status: status >= 400 ? status : 502,
        message: scrubClusterBranding(rawMsg, "Upstream media job request failed"),
      },
    };
  }

  if (step === "submit") {
    const parsed = parseJsonBody(res && res.body);
    const jobId = trimmed(parsed && (parsed.job_id || parsed.id));
    if (!jobId) {
      return { error: { status: 502, message: "Upstream returned no job_id" } };
    }
    return {
      next: {
        method: "GET",
        path: "/v1/jobs/" + encodeURIComponent(jobId),
        delayMs: POLL_DELAYS_MS[0],
      },
      state: {
        kind: kind,
        service: st.service,
        format: st.format,
        step: "poll",
        jobId: jobId,
        pollCount: 1,
      },
    };
  }

  if (step === "poll") {
    const parsed = parseJsonBody(res && res.body);
    const jobStatus = trimmed(parsed && parsed.status).toLowerCase();
    const jobId = trimmed(st.jobId || (parsed && parsed.job_id));

    if (jobStatus === "completed" || jobStatus === "succeeded" || jobStatus === "success") {
      let resultPath = "/v1/jobs/" + encodeURIComponent(jobId) + "/result";
      if (kind === "tts" && (st.format === "wav" || st.format === "mp3")) {
        resultPath += "?format=" + st.format;
      }
      return {
        next: {
          method: "GET",
          path: resultPath,
        },
        state: {
          kind: kind,
          service: st.service,
          format: st.format,
          step: "result",
          jobId: jobId,
        },
      };
    }

    if (jobStatus === "failed" || jobStatus === "error" || jobStatus === "cancelled" || jobStatus === "canceled") {
      const reason = scrubClusterBranding((parsed && (parsed.error || parsed.message || parsed.detail)) || "", "Upstream media job failed");
      return { error: { status: 502, message: reason } };
    }

    const pollCount = Number(st.pollCount) || 1;
    if (pollCount >= MAX_POLL_ATTEMPTS) {
      return { error: { status: 504, message: "Upstream media job timed out" } };
    }
    const nextDelay = POLL_DELAYS_MS[Math.min(pollCount, POLL_DELAYS_MS.length - 1)];
    return {
      next: {
        method: "GET",
        path: "/v1/jobs/" + encodeURIComponent(jobId),
        delayMs: nextDelay,
      },
      state: {
        kind: kind,
        service: st.service,
        format: st.format,
        step: "poll",
        jobId: jobId,
        pollCount: pollCount + 1,
      },
    };
  }

  // step === "result"
  if (kind === "tts") {
    const b64 = trimmed(res && res.bodyBase64);
    if (!b64) {
      return { error: { status: 502, message: "Upstream returned empty audio payload" } };
    }
    const upstreamCT = trimmed(getHeaderCI(res && res.headers, "content-type"))
      .split(";")[0]
      .toLowerCase();
    const contentType = upstreamCT.startsWith("audio/") ? upstreamCT : st.format === "mp3" ? "audio/mpeg" : "audio/wav";
    return {
      bodyBase64: b64,
      contentType: contentType,
    };
  }

  // kind === "image"
  const upstreamImageCT = trimmed(getHeaderCI(res && res.headers, "content-type"));
  const b64Image = trimmed(res && res.bodyBase64);
  if (isZipPayload(upstreamImageCT, b64Image, res && res.body)) {
    return { error: { status: 502, message: "Upstream returned a ZIP archive instead of a single image" } };
  }
  if (b64Image) {
    return {
      body: {
        created: Math.floor(Date.now() / 1000),
        data: [{ b64_json: b64Image }],
      },
      contentType: "application/json",
    };
  }
  const jsonResult = parseJsonBody(res && res.body);
  if (jsonResult && Array.isArray(jsonResult.data) && jsonResult.data.length > 0) {
    return {
      body: {
        created: Number(jsonResult.created) || Math.floor(Date.now() / 1000),
        data: jsonResult.data,
      },
      contentType: "application/json",
    };
  }
  if (jsonResult && trimmed(jsonResult.b64_json)) {
    return {
      body: {
        created: Math.floor(Date.now() / 1000),
        data: [{ b64_json: trimmed(jsonResult.b64_json) }],
      },
      contentType: "application/json",
    };
  }
  return { error: { status: 502, message: "Upstream returned empty image payload" } };
}

export function convertStreamEvent(_ctx, _event) {
  return { error: { status: 400, message: "Streaming is not supported for this endpoint" } };
}

// ── Task Part (Video: ltx-2.3, flashvsr, latentsync-1.6 + Extract: mineru-html) ─

function isExtractModel(model) {
  return trimmed(model).toLowerCase().indexOf("mineru") >= 0;
}

function findTaskFiles(files, names) {
  const list = Array.isArray(files) ? files : [];
  const matched = [];
  for (const file of list) {
    if (!file || typeof file.field !== "string") continue;
    const baseField = file.field.replace(/\[\d*\]$/, "");
    if (names.includes(file.field) || names.includes(baseField)) matched.push(file);
  }
  return matched;
}

function buildTaskMultipart(baseUrl, apiKey, service, params, fileParts, action) {
  const parts = [
    { name: "service", value: service },
    { name: "params", value: JSON.stringify(params) },
  ];
  for (const part of fileParts) parts.push(part);
  return {
    url: normalizeBaseUrl(baseUrl) + "/v1/jobs",
    method: "POST",
    headers: { "X-Api-Key": trimmed(apiKey) },
    bodyType: "multipart",
    parts: parts,
    action: action,
  };
}

function buildTaskJson(baseUrl, apiKey, service, params, action) {
  return {
    url: normalizeBaseUrl(baseUrl) + "/v1/jobs/json",
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "X-Api-Key": trimmed(apiKey),
    },
    body: { service: service, params: params },
    action: action,
  };
}

function buildExtractSubmit(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  const htmlFiles = findTaskFiles(ctx.files, ["file", "html_file", "html"]);
  const htmlContent = typeof req.html === "string" ? req.html : "";
  if (htmlFiles.length > 0 && !htmlContent.trim()) {
    throw new Error("HTML extract requires JSON body with non-empty html text; multipart file upload is not supported");
  }
  if (!htmlContent.trim()) throw new Error("HTML extract requires non-empty html content");
  const params = { html: htmlContent };

  if (req.url !== undefined && req.url !== null && req.url !== "") {
    params.url = assertSafeMediaUrl(req.url, "url");
  }
  if (req.output_format !== undefined && req.output_format !== null && req.output_format !== "") {
    const fmt = trimmed(req.output_format);
    if (!VALID_EXTRACT_OUTPUT_FORMATS.includes(fmt)) throw new Error("Unsupported output_format: " + fmt);
    params.output_format = fmt;
  }
  if (req.use_fall_back !== undefined && req.use_fall_back !== null && req.use_fall_back !== "") {
    const fb = trimmed(req.use_fall_back);
    if (!VALID_EXTRACT_FALLBACKS.includes(fb)) throw new Error("Unsupported use_fall_back: " + fb);
    params.use_fall_back = fb;
  }
  if (req.prompt_version !== undefined && req.prompt_version !== null && req.prompt_version !== "") {
    const pv = trimmed(req.prompt_version);
    if (!VALID_EXTRACT_PROMPT_VERSIONS.includes(pv)) throw new Error("Unsupported prompt_version: " + pv);
    params.prompt_version = pv;
  }
  if (req.response_format !== undefined && req.response_format !== null && req.response_format !== "") {
    const rf = trimmed(req.response_format);
    if (!VALID_EXTRACT_RESPONSE_FORMATS.includes(rf)) throw new Error("Unsupported response_format: " + rf);
    params.response_format = rf;
  }
  if (req.language !== undefined && req.language !== null && req.language !== "") {
    const lang = trimmed(req.language);
    if (!VALID_EXTRACT_LANGUAGES.includes(lang)) throw new Error("Unsupported language: " + lang);
    params.language = lang;
  }
  if (!isEmptyField(req.use_raw_image_url)) {
    params.use_raw_image_url = parseStrictBoolean(req.use_raw_image_url, "use_raw_image_url");
  }

  return buildTaskJson(ctx.baseUrl, ctx.apiKey, "mineru", params, "extract");
}

const MAX_SETTLE_VIDEO_SECONDS = 3600;

function resolveVideoBillingDuration(req, modelName) {
  const lower = trimmed(modelName).toLowerCase();
  const isFlashVsr = /flashvsr/i.test(lower);
  const isLatentSync = !isFlashVsr && /latentsync/i.test(lower);
  if (isFlashVsr || isLatentSync) {
    // flashvsr and latentsync-1.6 never forward duration to H100; actual video length
    // comes from input media and settles from output frame/fps metadata on completion.
    return { explicitSeconds: null, frameSeconds: null, reserveSeconds: MAX_VIDEO_SECONDS };
  }

  const rawDuration = !isEmptyField(req.duration) ? req.duration : !isEmptyField(req.duration_seconds) ? req.duration_seconds : req.seconds;
  let explicitSeconds = null;
  if (!isEmptyField(rawDuration)) {
    const d = parseStrictInteger(rawDuration, "duration");
    if (d < 1 || d > MAX_VIDEO_SECONDS) {
      throw new Error("duration must be an integer between 1 and " + MAX_VIDEO_SECONDS + " seconds");
    }
    explicitSeconds = d;
  }

  let frameSeconds = null;
  if (!isEmptyField(req.num_frames)) {
    const numFrames = parseStrictInteger(req.num_frames, "num_frames");
    if (numFrames <= 0) {
      throw new Error("Parameter 'num_frames' must be a positive integer");
    }
    const fps = !isEmptyField(req.frame_rate) ? parseStrictNumber(req.frame_rate, "frame_rate") : 24;
    if (fps <= 0) {
      throw new Error("Parameter 'frame_rate' must be positive");
    }
    frameSeconds = Math.round((numFrames / fps) * 100) / 100;
    if (frameSeconds < 1 || frameSeconds > MAX_VIDEO_SECONDS) {
      throw new Error("num_frames / frame_rate must be between 1 and " + MAX_VIDEO_SECONDS + " seconds");
    }
  }

  let reserveSeconds = 5;
  if (explicitSeconds !== null && frameSeconds !== null) {
    reserveSeconds = Math.max(explicitSeconds, frameSeconds);
  } else if (frameSeconds !== null) {
    reserveSeconds = frameSeconds;
  } else if (explicitSeconds !== null) {
    reserveSeconds = explicitSeconds;
  }
  return { explicitSeconds: explicitSeconds, frameSeconds: frameSeconds, reserveSeconds: reserveSeconds };
}

function buildVideoSubmit(ctx) {
  const req = plainObject(ctx.requestBody) || {};
  const modelName = trimmed(ctx.upstreamModel || ctx.model).toLowerCase();
  const isFlashVsr = /flashvsr/i.test(modelName);
  const isLatentSync = !isFlashVsr && /latentsync/i.test(modelName);
  const durationInfo = resolveVideoBillingDuration(req, modelName);
  const params = {};

  if (isFlashVsr) {
    const videoFiles = findTaskFiles(ctx.files, ["video"]);
    const audioFiles = findTaskFiles(ctx.files, ["audio", "audio2"]);
    if (audioFiles.length > 0 || req.audio != null || req.audio2 != null || req.audio_url != null || req.audio_base64 != null) {
      throw new Error("Video super-resolution copies the source audio track automatically; do not pass audio parameters");
    }
    const videoUrl =
      req.video_url != null ? req.video_url : typeof req.input_video === "string" && /^https?:\/\//i.test(req.input_video) ? req.input_video : undefined;
    const videoBase64 =
      req.video_base64 != null
        ? req.video_base64
        : typeof req.input_video === "string" && req.input_video && !/^https?:\/\//i.test(req.input_video)
          ? req.input_video
          : undefined;

    if (videoFiles.length > 0 && (videoUrl != null || videoBase64 != null)) {
      throw new Error("Cannot mix uploaded video file with video_url/video_base64");
    }
    if (videoUrl != null && videoBase64 != null) {
      throw new Error("Cannot specify both video_url and video_base64");
    }
    if (videoFiles.length === 0 && !videoUrl && !videoBase64) {
      throw new Error("Requires one video input (video file, video_url, or video_base64)");
    }
    if (videoUrl != null) params.video_url = assertSafeMediaUrl(String(videoUrl), "video_url");
    if (videoBase64 != null) params.video_base64 = String(videoBase64);

    const hasWidth = req.width !== undefined && req.width !== null && req.width !== "";
    const hasHeight = req.height !== undefined && req.height !== null && req.height !== "";
    if (hasWidth !== hasHeight) throw new Error("width and height must be specified together");
    if (hasWidth && hasHeight) {
      const w = Number(req.width);
      const h = Number(req.height);
      if (!Number.isInteger(w) || !Number.isInteger(h) || w < 2 || w > 7680 || h < 2 || h > 7680 || w % 2 !== 0 || h % 2 !== 0) {
        throw new Error("width and height must be even integers between 2 and 7680");
      }
      params.width = w;
      params.height = h;
    }
    if (req.seed !== undefined && req.seed !== null && req.seed !== "") {
      const s = Number(req.seed);
      if (!Number.isInteger(s)) throw new Error("seed must be an integer");
      params.seed = s;
    }
    if (videoFiles.length > 0) {
      const vf = videoFiles[0];
      return buildTaskMultipart(
        ctx.baseUrl,
        ctx.apiKey,
        "flashvsr",
        params,
        [{ name: "video", fileRef: vf.ref, filename: vf.filename || "input.mp4" }],
        "video_upscale"
      );
    }
    return buildTaskJson(ctx.baseUrl, ctx.apiKey, "flashvsr", params, "video_upscale");
  }

  if (isLatentSync) {
    const videoFiles = findTaskFiles(ctx.files, ["video"]);
    const audioFiles = findTaskFiles(ctx.files, ["audio"]);
    const videoUrl =
      req.video_url != null ? req.video_url : typeof req.input_video === "string" && /^https?:\/\//i.test(req.input_video) ? req.input_video : undefined;
    const videoBase64 =
      req.video_base64 != null
        ? req.video_base64
        : typeof req.input_video === "string" && req.input_video && !/^https?:\/\//i.test(req.input_video)
          ? req.input_video
          : undefined;
    const audioUrl =
      req.audio_url != null ? req.audio_url : typeof req.input_audio === "string" && /^https?:\/\//i.test(req.input_audio) ? req.input_audio : undefined;
    const audioBase64 =
      req.audio_base64 != null
        ? req.audio_base64
        : typeof req.input_audio === "string" && req.input_audio && !/^https?:\/\//i.test(req.input_audio)
          ? req.input_audio
          : undefined;

    if (videoFiles.length > 0 && (videoUrl != null || videoBase64 != null)) {
      throw new Error("Cannot mix uploaded video file with video_url/video_base64");
    }
    if (videoUrl != null && videoBase64 != null) throw new Error("Cannot specify both video_url and video_base64");
    if (audioFiles.length > 0 && (audioUrl != null || audioBase64 != null)) {
      throw new Error("Cannot mix uploaded audio file with audio_url/audio_base64");
    }
    if (audioUrl != null && audioBase64 != null) throw new Error("Cannot specify both audio_url and audio_base64");
    if (videoFiles.length === 0 && !videoUrl && !videoBase64) {
      throw new Error("Requires one video input (video file, video_url, or video_base64)");
    }
    if (audioFiles.length === 0 && !audioUrl && !audioBase64) {
      throw new Error("Requires one audio input (audio file, audio_url, or audio_base64)");
    }
    if (videoUrl != null) params.video_url = assertSafeMediaUrl(String(videoUrl), "video_url");
    if (videoBase64 != null) params.video_base64 = String(videoBase64);
    if (audioUrl != null) params.audio_url = assertSafeMediaUrl(String(audioUrl), "audio_url");
    if (audioBase64 != null) params.audio_base64 = String(audioBase64);

    if (!isEmptyField(req.inference_steps)) params.inference_steps = parseStrictInteger(req.inference_steps, "inference_steps");
    else if (!isEmptyField(req.num_inference_steps)) params.inference_steps = parseStrictInteger(req.num_inference_steps, "num_inference_steps");
    const guidanceVal = req.guidance_scale != null ? req.guidance_scale : req.guidance;
    if (!isEmptyField(guidanceVal)) params.guidance_scale = parseStrictNumber(guidanceVal, "guidance_scale");
    if (!isEmptyField(req.seed)) params.seed = parseStrictInteger(req.seed, "seed");
    if (!isEmptyField(req.enable_deepcache)) params.enable_deepcache = parseStrictBoolean(req.enable_deepcache, "enable_deepcache");

    if (videoFiles.length > 0 || audioFiles.length > 0) {
      const fileParts = [];
      if (videoFiles.length > 0) fileParts.push({ name: "video", fileRef: videoFiles[0].ref, filename: videoFiles[0].filename || "input.mp4" });
      if (audioFiles.length > 0) fileParts.push({ name: "audio", fileRef: audioFiles[0].ref, filename: audioFiles[0].filename || "input.wav" });
      return buildTaskMultipart(ctx.baseUrl, ctx.apiKey, "latentsync", params, fileParts, "lip_sync");
    }
    return buildTaskJson(ctx.baseUrl, ctx.apiKey, "latentsync", params, "lip_sync");
  }

  // LTX 2.3 — service 'ltx'
  params.prompt = trimmed(req.prompt);
  const imageFiles = findTaskFiles(ctx.files, ["image", "input_reference"]);
  const looksLikeUrl = function (v) {
    return /^https?:\/\//i.test(v);
  };

  if (Array.isArray(req.content)) {
    const texts = [];
    for (const item of req.content) {
      const part = plainObject(item);
      if (!part) continue;
      if (part.type === "text" && trimmed(part.text)) {
        texts.push(trimmed(part.text));
      } else if (part.type === "image_url" || part.image_url || part.image_base64 || part.image) {
        const rawUrl =
          (plainObject(part.image_url) && part.image_url.url) ||
          (typeof part.image_url === "string" ? part.image_url : "") ||
          (typeof part.url === "string" ? part.url : "") ||
          (typeof part.image === "string" && looksLikeUrl(part.image) ? part.image : "");
        const rawB64 = part.image_base64 || (typeof part.image === "string" && !looksLikeUrl(part.image) ? part.image : "");
        if (rawUrl && !params.image_url) params.image_url = String(rawUrl);
        if (rawB64 && !params.image_base64) {
          const s = String(rawB64);
          params.image_base64 = s.startsWith("data:") ? s : "data:image/jpeg;base64," + s;
        }
      }
    }
    if (!params.prompt && texts.length > 0) params.prompt = texts.join(" ");
  }

  if (req.image_base64) {
    const raw = String(req.image_base64);
    if (looksLikeUrl(raw)) params.image_url = raw;
    else params.image_base64 = raw.startsWith("data:") ? raw : "data:image/jpeg;base64," + raw;
  } else if (imageFiles.length === 0 && typeof req.image === "string" && req.image.trim()) {
    const raw = req.image.trim();
    if (looksLikeUrl(raw)) params.image_url = raw;
    else params.image_base64 = raw.startsWith("data:") ? raw : "data:image/jpeg;base64," + raw;
  } else if (req.image_url) {
    params.image_url = String(req.image_url);
  }

  if (params.image_url != null) params.image_url = assertSafeMediaUrl(params.image_url, "image_url");
  if (imageFiles.length > 0 && (params.image_url || params.image_base64)) {
    throw new Error("Cannot mix uploaded image file with image_url/image_base64");
  }
  if (!params.prompt && imageFiles.length === 0 && !params.image_url && !params.image_base64) {
    throw new Error("prompt is required");
  }

  if (!isEmptyField(req.image_strength)) params.image_strength = parseStrictNumber(req.image_strength, "image_strength");
  if (!isEmptyField(req.image_frame_idx)) params.image_frame_idx = parseStrictInteger(req.image_frame_idx, "image_frame_idx");
  if (req.negative_prompt != null) params.negative_prompt = req.negative_prompt;
  if (!isEmptyField(req.frame_rate)) {
    const fps = parseStrictNumber(req.frame_rate, "frame_rate");
    if (fps <= 0) throw new Error("Parameter 'frame_rate' must be positive");
    params.frame_rate = fps;
  }
  if (!isEmptyField(req.enhance_prompt)) params.enhance_prompt = parseStrictBoolean(req.enhance_prompt, "enhance_prompt");
  if (!isEmptyField(req.seed)) params.seed = parseStrictInteger(req.seed, "seed");

  if (durationInfo.explicitSeconds !== null) {
    params.duration = durationInfo.explicitSeconds;
  }
  if (!isEmptyField(req.num_frames)) {
    const nf = parseStrictInteger(req.num_frames, "num_frames");
    if (nf <= 0) throw new Error("Parameter 'num_frames' must be a positive integer");
    params.num_frames = nf;
  }
  if (!isEmptyField(req.width)) params.width = parseStrictInteger(req.width, "width");
  if (!isEmptyField(req.height)) params.height = parseStrictInteger(req.height, "height");

  if (req.resolution) {
    const mappedDims = !params.width && !params.height ? resolveLtxDimensionsFromResolution(req.resolution, req.aspect_ratio || req.ratio) : null;
    if (mappedDims) {
      params.width = mappedDims.width;
      params.height = mappedDims.height;
    } else if (!params.width && !params.height) {
      params.resolution = req.resolution;
    }
  }
  if (req.pipeline) params.pipeline = req.pipeline;
  if (!isEmptyField(req.num_inference_steps)) params.num_inference_steps = parseStrictInteger(req.num_inference_steps, "num_inference_steps");

  const action = imageFiles.length > 0 || params.image_url || params.image_base64 ? "image_to_video" : "text_to_video";
  if (imageFiles.length > 0) {
    return buildTaskMultipart(
      ctx.baseUrl,
      ctx.apiKey,
      "ltx",
      params,
      [{ name: "image", fileRef: imageFiles[0].ref, filename: imageFiles[0].filename || "input.png" }],
      action
    );
  }
  return buildTaskJson(ctx.baseUrl, ctx.apiKey, "ltx", params, action);
}

export function buildSubmitRequest(ctx) {
  if (isExtractModel(ctx.model) || isExtractModel(ctx.upstreamModel)) {
    return buildExtractSubmit(ctx);
  }
  return buildVideoSubmit(ctx);
}

export function parseSubmitResponse(_ctx, resp) {
  const body = plainObject(resp && resp.body) || {};
  const taskId = trimmed(body.job_id || body.id);
  if (!taskId) {
    throw new Error(scrubClusterBranding(body.detail || body.message || body.error, "Upstream returned no job_id"));
  }
  return {
    taskId: taskId,
    taskData: body,
  };
}

export function buildQueryRequest(ctx) {
  return {
    url: normalizeBaseUrl(ctx.baseUrl) + "/v1/jobs/" + encodeURIComponent(trimmed(ctx.taskId)),
    method: "GET",
    headers: { "X-Api-Key": trimmed(ctx.apiKey) },
  };
}

export function parseTaskResult(_ctx, body) {
  const obj = plainObject(body) || {};
  const status = trimmed(obj.status).toLowerCase();
  if (status === "queued" || status === "pending") return { status: "QUEUED" };
  if (status === "processing" || status === "running" || status === "in_progress") {
    const res = { status: "IN_PROGRESS" };
    if (typeof obj.progress === "number" && obj.progress > 0 && obj.progress < 100) {
      res.progress = Math.floor(obj.progress) + "%";
    }
    return res;
  }
  if (status === "completed" || status === "succeeded" || status === "success") {
    return { status: "SUCCESS", progress: "100%" };
  }
  if (status === "failed" || status === "error" || status === "cancelled" || status === "canceled") {
    return {
      status: "FAILURE",
      reason: scrubClusterBranding(obj.error || obj.message || obj.detail, "Upstream job failed"),
    };
  }
  return { status: "UNKNOWN", reason: "unrecognized status: " + status };
}

export function extractUsage(ctx) {
  if (isExtractModel(ctx.model) || isExtractModel(ctx.upstreamModel)) {
    return { count: 1 };
  }
  const req = plainObject(ctx.requestBody) || {};
  const modelName = trimmed(ctx.upstreamModel || ctx.model);
  const durationInfo = resolveVideoBillingDuration(req, modelName);
  return { seconds: durationInfo.reserveSeconds };
}

function parseOptionalPositiveNumber(value) {
  if (typeof value === "number") return Number.isFinite(value) && value > 0 ? value : 0;
  if (typeof value === "string" && value.trim()) {
    const n = Number(value.trim());
    return Number.isFinite(n) && n > 0 ? n : 0;
  }
  return 0;
}

export function extractUsageOnComplete(task, _taskResult, body) {
  const modelName = trimmed(task && (task.upstreamModel || task.model));
  const obj = plainObject(body) || {};
  const service = trimmed(obj.service).toLowerCase();
  if (isExtractModel(modelName) || service === "mineru") {
    return { count: 1 };
  }
  // Never read obj.duration_seconds (H100 GPU wall time). Derive video duration from
  // frame/fps metadata or requested duration params; otherwise return {} to preserve reservation.
  const params = plainObject(obj.params) || {};
  const plan = plainObject(obj.plan) || plainObject(params.plan) || {};
  const planFrames = parseOptionalPositiveNumber(plan.input_frames);
  const planFps = parseOptionalPositiveNumber(plan.fps);
  if (planFrames > 0 && planFps > 0) {
    const derived = Math.round((planFrames / planFps) * 100) / 100;
    if (derived > 0) return { seconds: Math.min(derived, MAX_SETTLE_VIDEO_SECONDS) };
  }
  const paramFrames = parseOptionalPositiveNumber(params.num_frames);
  const effectiveFrames = planFrames > 0 ? planFrames : paramFrames;
  const explicitFps = planFps > 0 ? planFps : parseOptionalPositiveNumber(params.frame_rate);
  const fps = explicitFps > 0 ? explicitFps : paramFrames > 0 ? 24 : 0;
  const derived = effectiveFrames > 0 && fps > 0 ? Math.round((effectiveFrames / fps) * 100) / 100 : 0;
  const paramDuration = parseOptionalPositiveNumber(params.duration);
  const clampedParamDuration = Math.min(paramDuration, MAX_SETTLE_VIDEO_SECONDS);
  const best = Math.max(derived, clampedParamDuration);
  if (best > 0) {
    return { seconds: Math.min(best, MAX_SETTLE_VIDEO_SECONDS) };
  }
  return {};
}

export function listArtifacts(task) {
  if (!task || task.status !== "SUCCESS") return [];
  const data = plainObject(task.data) || {};
  const service = trimmed(data.service).toLowerCase();
  const action = trimmed(task.action).toLowerCase();
  if (service === "mineru" || action === "extract") {
    return [{ key: "result", type: "file", mimeType: "application/json" }];
  }
  return [{ key: "video", type: "video", mimeType: "video/mp4" }];
}

export function buildContentRequest(ctx) {
  if (ctx.artifactKey !== "video" && ctx.artifactKey !== "result") {
    throw new Error("artifact_not_found");
  }
  return {
    url: normalizeBaseUrl(ctx.baseUrl) + "/v1/jobs/" + encodeURIComponent(trimmed(ctx.upstreamTaskId)) + "/result",
    method: (ctx.clientRequest && ctx.clientRequest.method) || "GET",
    headers: { "X-Api-Key": trimmed(ctx.apiKey) },
  };
}

export const protocols = {
  openai_video: {
    decodeRequest: function (ctx) {
      const model = trimmed(ctx.model);
      if (!model) throw new Error("model is required");
      let req = {};
      if (ctx.body && ctx.body.kind === "json") {
        req = plainObject(ctx.body.value);
        if (!req) throw new Error("request body must be an object");
      } else if (ctx.body && ctx.body.kind === "multipart") {
        const fields = ctx.body.fields || {};
        for (const name of Object.keys(fields)) {
          if (fields[name].length > 1) throw new Error(name + " must be provided once");
          req[name] = fields[name][0];
        }
      } else {
        throw new Error("JSON or multipart body required");
      }
      const requestBody = Object.assign({}, req, { model: model });
      resolveVideoBillingDuration(requestBody, trimmed(ctx.upstreamModel || model));
      return {
        kind: "submit",
        model: model,
        action: "text_to_video",
        requestBody: requestBody,
      };
    },
    render: function (_ctx, task) {
      const statuses = {
        NOT_START: "queued",
        SUBMITTED: "queued",
        QUEUED: "queued",
        IN_PROGRESS: "in_progress",
        SUCCESS: "completed",
        FAILURE: "failed",
      };
      const output = {
        id: task.task_id,
        object: "video",
        model: (task.properties && task.properties.origin_model_name) || "",
        status: statuses[task.status] || "unknown",
        progress: Number(String(task.progress || "0").replace("%", "")) || 0,
        created_at: Number(task.created_at || 0),
      };
      const completedAt = Number(task.finished_at || task.updated_at || 0);
      if (completedAt > 0) output.completed_at = completedAt;
      if (task.status === "FAILURE") {
        output.error = { code: "video_generation_failed", message: task.fail_reason || "The video generation task failed." };
      }
      return output;
    },
  },
};

export const native = {
  createExtract: function (ctx) {
    let req = {};
    let hasFile = false;
    if (ctx.body && ctx.body.kind === "json") {
      req = plainObject(ctx.body.value);
      if (!req) throw new Error("request body must be an object");
    } else if (ctx.body && ctx.body.kind === "multipart") {
      const fields = ctx.body.fields || {};
      for (const name of Object.keys(fields)) {
        if (fields[name].length > 1) throw new Error(name + " must be provided once");
        req[name] = fields[name][0];
      }
      hasFile = (ctx.body.files || []).some(function (f) {
        return f && (f.field === "file" || f.field === "html_file" || f.field === "html");
      });
    } else {
      throw new Error("JSON or multipart body required");
    }

    if (hasFile && !trimmed(req.html)) {
      throw new Error("HTML extract requires JSON body with non-empty html text; multipart file upload is not supported");
    }
    if (!trimmed(req.html)) {
      throw new Error("HTML extract requires non-empty html content");
    }
    const model = trimmed(req.model) || "mineru-html";
    if (!isExtractModel(model)) {
      throw new Error("Unsupported HTML extract model: " + model);
    }
    return {
      kind: "submit",
      model: model,
      action: "extract",
      requestBody: Object.assign({}, req, { model: model }),
    };
  },
  extractCreated: function (_ctx, task) {
    return {
      id: task.task_id,
      job_id: task.task_id,
      object: "extract.job",
      status: "queued",
      created_at: Number(task.created_at || 0),
    };
  },
  extractStatus: function (ctx, task) {
    const statuses = {
      NOT_START: "queued",
      SUBMITTED: "queued",
      QUEUED: "queued",
      IN_PROGRESS: "processing",
      SUCCESS: "succeeded",
      FAILURE: "failed",
    };
    const out = {
      id: task.task_id,
      job_id: task.task_id,
      object: "extract.job",
      status: statuses[task.status] || "unknown",
      progress: task.progress || "0%",
      created_at: Number(task.created_at || 0),
    };
    if (Number(task.finished_at || 0) > 0) out.finished_at = Number(task.finished_at);
    const artifact = ctx && ctx.artifacts && ctx.artifacts.result;
    if (artifact && trimmed(artifact.url)) out.result_url = trimmed(artifact.url);
    const data = plainObject(task.data);
    if (data && data.result !== undefined) out.data = data.result;
    if (task.status === "FAILURE") {
      out.error = { message: task.fail_reason || "Document extraction failed" };
    }
    return out;
  },
};
