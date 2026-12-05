import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { CaptureBox } from './CaptureBox';
import { imageType } from '../tasksApi';

vi.mock('../tasksApi', async (orig) => ({ ...(await orig<typeof import('../tasksApi')>()), inbox: async () => 'cal_inbox', createTask: vi.fn() }));
vi.mock('../calendarApi', () => ({ listCalendars: async () => [], createCalendar: vi.fn() }));

afterEach(cleanup);

const png = [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0x0d];
const jpeg = [0xff, 0xd8, 0xff, 0xe0, 0, 0x10, 0x4a, 0x46, 0x49, 0x46, 0, 1];
const webp = [...'RIFF'].map((c) => c.charCodeAt(0)).concat([0, 0, 0, 0], [...'WEBP'].map((c) => c.charCodeAt(0)));

function paste(bytes: number[] | string, type = 'image/png') {
  render(<CaptureBox onClose={() => {}} />);
  const file = new File([typeof bytes === 'string' ? bytes : new Uint8Array(bytes)], 'clip', { type });
  fireEvent.paste(document.getElementById('capture-text')!, { clipboardData: { files: [file] } });
}

describe('imageType', () => {
  it('names PNG, JPEG and WebP by their bytes, and nothing else', () => {
    expect(imageType(new Uint8Array(png))).toBe('image/png');
    expect(imageType(new Uint8Array(jpeg))).toBe('image/jpeg');
    expect(imageType(new Uint8Array(webp))).toBe('image/webp');
    for (const b of [[], [0x89, 0x50, 0x4e, 0x47], [...'GIF89a'].map((c) => c.charCodeAt(0)), [...'RIFF\0\0\0\0WAVE'].map((c) => c.charCodeAt(0))]) {
      expect(imageType(new Uint8Array(b))).toBe('');
    }
  });
});

describe('CaptureBox paste', () => {
  it('refuses a non-image labelled image/png with a clear message', async () => {
    paste('<svg onload=alert(1)>');
    expect((await screen.findByRole('alert')).textContent).toBe('That paste is not a PNG, JPEG or WebP image.');
    expect(document.querySelector('.tk-image')).toBeNull();
  });

  it('attaches a real image, named by its bytes rather than its label', async () => {
    paste(jpeg, 'image/png');
    expect((await screen.findByRole('img')).getAttribute('alt')).toMatch(/^Pasted image Screenshot \d\d:\d\d\.jpg$/);
    expect(screen.queryByRole('alert')).toBeNull();
  });
});
