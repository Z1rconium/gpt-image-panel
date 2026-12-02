import http from 'k6/http';
import { check, sleep } from 'k6';
import { Rate, Trend } from 'k6/metrics';

const BASE_URL = __ENV.BASE_URL || 'http://127.0.0.1:9090';
const ACCESS_KEY = __ENV.ACCESS_KEY || '';
const SAMPLE_IMAGE = __ENV.SAMPLE_IMAGE || '';
const ENABLE_GENERATE_SCENARIO = (__ENV.ENABLE_GENERATE_SCENARIO || 'false') === 'true';

const gallerySearchDuration = new Trend('gallery_search_duration_ms');
const downloadDuration = new Trend('file_download_duration_ms');
const sseConnectSuccess = new Rate('sse_connect_success');

export const options = {
  scenarios: {
    gallery_pagination: {
      executor: 'constant-vus',
      vus: Number(__ENV.GALLERY_VUS || 10),
      duration: __ENV.DURATION || '30s',
      exec: 'galleryPagination',
    },
    file_download: {
      executor: 'constant-vus',
      vus: Number(__ENV.DOWNLOAD_VUS || 5),
      duration: __ENV.DURATION || '30s',
      exec: 'fileDownload',
    },
    sse_connections: {
      executor: 'constant-vus',
      vus: Number(__ENV.SSE_VUS || 20),
      duration: __ENV.DURATION || '30s',
      exec: 'sseLongConnections',
    },
    ...(ENABLE_GENERATE_SCENARIO
      ? {
          concurrent_generate: {
            executor: 'constant-vus',
            vus: Number(__ENV.GENERATE_VUS || 4),
            duration: __ENV.DURATION || '30s',
            exec: 'concurrentGenerate',
          },
        }
      : {}),
  },
  thresholds: {
    http_req_failed: ['rate<0.02'],
    gallery_search_duration_ms: ['p(95)<500'],
    file_download_duration_ms: ['p(95)<500'],
    sse_connect_success: ['rate>0.99'],
  },
};

export function setup() {
  const jar = http.cookieJar();
  if (!ACCESS_KEY) {
    return { cookieHeader: '' };
  }
  const res = http.post(
    `${BASE_URL}/api/access`,
    JSON.stringify({ access_key: ACCESS_KEY }),
    {
      headers: {
        'Content-Type': 'application/json',
        Origin: BASE_URL,
      },
      jar,
    }
  );
  check(res, {
    'access unlock succeeded': (r) => r.status === 200,
  });
  const cookies = jar.cookiesForURL(BASE_URL);
  const parts = [];
  for (const [name, vals] of Object.entries(cookies)) {
    if (Array.isArray(vals) && vals.length > 0) {
      parts.push(`${name}=${vals[0]}`);
    }
  }
  return { cookieHeader: parts.join('; ') };
}

function baseHeaders(data, extra = {}) {
  const headers = { ...extra };
  if (data && data.cookieHeader) {
    headers.Cookie = data.cookieHeader;
  }
  return headers;
}

export function galleryPagination(data) {
  const listRes = http.get(
    `${BASE_URL}/api/gallery?page=1&page_size=24&include_counts=true`,
    { headers: baseHeaders(data) }
  );
  check(listRes, {
    'gallery page 1 status 200': (r) => r.status === 200,
  });

  const searchRes = http.post(
    `${BASE_URL}/api/gallery/search`,
    JSON.stringify({ page: 1, page_size: 24, prompt: 'portrait' }),
    {
      headers: baseHeaders(data, {
        'Content-Type': 'application/json',
        Origin: BASE_URL,
      }),
    }
  );
  gallerySearchDuration.add(searchRes.timings.duration);
  check(searchRes, {
    'gallery search status 200': (r) => r.status === 200,
  });

  if (listRes.status === 200) {
    const parsed = listRes.json();
    if (parsed && parsed.next_cursor) {
      const curRes = http.get(
        `${BASE_URL}/api/gallery?page=2&page_size=24&cursor=${encodeURIComponent(parsed.next_cursor)}&direction=next`,
        { headers: baseHeaders(data) }
      );
      check(curRes, {
        'gallery cursor status 200': (r) => r.status === 200,
      });
    }
  }
  sleep(0.2);
}

export function fileDownload(data) {
  let filename = SAMPLE_IMAGE;
  if (!filename) {
    const listRes = http.get(`${BASE_URL}/api/gallery?page=1&page_size=1`, {
      headers: baseHeaders(data),
    });
    if (listRes.status === 200) {
      const items = listRes.json('images') || [];
      if (items.length > 0) {
        filename = items[0].filename || '';
      }
    }
  }
  if (!filename) {
    const healthRes = http.get(`${BASE_URL}/health`);
    downloadDuration.add(healthRes.timings.duration);
    check(healthRes, { 'health fallback 200': (r) => r.status === 200 });
    sleep(0.2);
    return;
  }

  const imgRes = http.get(`${BASE_URL}/api/image/${encodeURIComponent(filename)}`, {
    headers: baseHeaders(data),
  });
  downloadDuration.add(imgRes.timings.duration);
  check(imgRes, {
    'image download 200': (r) => r.status === 200,
  });
  sleep(0.2);
}

export function sseLongConnections(data) {
  const res = http.get(`${BASE_URL}/api/generate/jobs/events`, {
    headers: baseHeaders(data, { Accept: 'text/event-stream' }),
    timeout: '3s',
  });
  const ok = res.status === 200 || (res.error_code === 1050 && res.body && res.body.includes('event: jobs'));
  sseConnectSuccess.add(ok);
  sleep(0.5);
}

export function concurrentGenerate(data) {
  const res = http.post(
    `${BASE_URL}/api/generate`,
    JSON.stringify({ prompt: 'k6 load test studio light', n: 1 }),
    {
      headers: baseHeaders(data, {
        'Content-Type': 'application/json',
        Origin: BASE_URL,
      }),
    }
  );
  check(res, {
    'generate accepted or backpressure 429': (r) => r.status === 200 || r.status === 202 || r.status === 429,
  });
  sleep(0.5);
}
