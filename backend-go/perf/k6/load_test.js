import http from 'k6/http';
import { check, sleep } from 'k6';
import { Trend } from 'k6/metrics';

const BASE_URL = __ENV.BASE_URL || 'http://127.0.0.1:9090';
const ACCESS_KEY = __ENV.ACCESS_KEY || '';
const SAMPLE_IMAGE = __ENV.SAMPLE_IMAGE || '';
const ENABLE_GENERATE_SCENARIO = (__ENV.ENABLE_GENERATE_SCENARIO || 'false') === 'true';

const gallerySearchDuration = new Trend('gallery_search_duration_ms');
const downloadDuration = new Trend('file_download_duration_ms');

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
    checks: ['rate>0.98'],
    gallery_search_duration_ms: ['p(95)<500'],
    file_download_duration_ms: ['p(95)<500'],
  },
};

export function setup() {
  if (!SAMPLE_IMAGE) {
    throw new Error('Set SAMPLE_IMAGE to a seeded gallery filename. See backend-go/perf/k6/README.md.');
  }
  let cookieHeader = '';
  if (ACCESS_KEY) {
    const jar = http.cookieJar();
    const res = http.post(
      `${BASE_URL}/api/access`,
      JSON.stringify({ access_key: ACCESS_KEY }),
      { headers: { 'Content-Type': 'application/json', Origin: BASE_URL }, jar }
    );
    if (res.status !== 200) throw new Error(`Access unlock failed with status ${res.status}`);
    cookieHeader = Object.entries(jar.cookiesForURL(BASE_URL))
      .map(([name, values]) => `${name}=${values[0]}`)
      .join('; ');
  }
  const data = { cookieHeader, sampleImage: SAMPLE_IMAGE };
  // The shared API contract only guarantees GET on media routes; some
  // backends (for example the Python v2.0.1 baseline) do not answer HEAD.
  const response = http.get(`${BASE_URL}/api/image/${encodeURIComponent(SAMPLE_IMAGE)}`, {
    headers: baseHeaders(data),
    responseType: 'binary',
  });
  if (response.status !== 200 || !(response.headers['Content-Type'] || '').startsWith('image/')) {
    throw new Error(`SAMPLE_IMAGE must name a downloadable gallery image. Got status ${response.status}.`);
  }
  return data;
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
    `${BASE_URL}/api/gallery?page=1&page_size=8&include_counts=true`,
    { headers: baseHeaders(data) }
  );
  check(listRes, {
    'gallery page 1 status 200': (r) => r.status === 200,
  });

  const searchRes = http.post(
    `${BASE_URL}/api/gallery/search`,
    JSON.stringify({ page: 1, page_size: 8, prompt: __ENV.GALLERY_PROMPT || 'L8 benchmark fixture' }),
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
        `${BASE_URL}/api/gallery?page=2&page_size=8&cursor=${encodeURIComponent(parsed.next_cursor)}&direction=next`,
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
  const response = http.get(`${BASE_URL}/api/image/${encodeURIComponent(data.sampleImage)}`, {
    headers: baseHeaders(data),
    responseType: 'binary',
  });
  downloadDuration.add(response.timings.duration);
  check(response, {
    'image download returned bytes': (r) => r.status === 200 && r.body && r.body.byteLength > 0,
  });
  sleep(0.2);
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
      responseCallback: http.expectedStatuses(200, 202, 429),
    }
  );
  check(res, {
    'generate accepted or backpressure 429': (r) => r.status === 200 || r.status === 202 || r.status === 429,
  });
  sleep(0.5);
}
