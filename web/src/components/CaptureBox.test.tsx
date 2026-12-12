import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { CaptureBox } from './CaptureBox';
import { createTask, imageType } from '../tasksApi';

vi.mock('../tasksApi', async (orig) => ({ ...(await orig<typeof import('../tasksApi')>()), inbox: async () => 'cal_inbox', createTask: vi.fn(async () => ({ calendar_id: 'cal_inbox', uid: 'u1', etag: 'e1' })) }));
vi.mock('../calendarApi', () => ({ listCalendars: async () => [], createCalendar: vi.fn() }));

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const png = [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0x0d];
const jpeg = [0xff, 0xd8, 0xff, 0xe0, 0, 0x10, 0x4a, 0x46, 0x49, 0x46, 0, 1];
const webp = [...'RIFF'].map((c) => c.charCodeAt(0)).concat([0, 0, 0, 0], [...'WEBP'].map((c) => c.charCodeAt(0)));
const mzExe = [0x4d, 0x5a, 0x90, 0x00, 0x03, 0x00, 0x00, 0x00, 0x04, 0x00, 0x00, 0x00];

function paste(bytes: number[] | string, type = 'image/png', name = 'clip') {
  render(<CaptureBox onClose={() => {}} />);
  const file = new File([typeof bytes === 'string' ? bytes : new Uint8Array(bytes)], name, { type });
  fireEvent.paste(document.getElementById('capture-text')!, { clipboardData: { files: [file] } });
}

describe('imageType', () => {
  it('names PNG, JPEG and WebP by their bytes, and nothing else', () => {
    expect(imageType(new Uint8Array(png))).toBe('image/png');
    expect(imageType(new Uint8Array(jpeg))).toBe('image/jpeg');
    expect(imageType(new Uint8Array(webp))).toBe('image/webp');
    for (const b of [[], mzExe, [0x89, 0x50, 0x4e, 0x47], [...'GIF89a'].map((c) => c.charCodeAt(0)), [...'RIFF\0\0\0\0WAVE'].map((c) => c.charCodeAt(0))]) {
      expect(imageType(new Uint8Array(b))).toBe('');
    }
  });
});

describe('CaptureBox paste', () => {
  it('refuses an executable labelled image/png with a clear message', async () => {
    paste(mzExe, 'image/png', 'fake.png');
    expect((await screen.findByRole('alert')).textContent).toBe('That paste is not a PNG, JPEG or WebP image.');
    expect(document.querySelector('.tk-image')).toBeNull();
  });

  it('refuses an SVG labelled image/png with a clear message', async () => {
    paste('<svg onload=alert(1)>', 'image/png');
    expect((await screen.findByRole('alert')).textContent).toBe('That paste is not a PNG, JPEG or WebP image.');
    expect(document.querySelector('.tk-image')).toBeNull();
  });

  it('refuses a non-image file pasted with a non-image MIME type', async () => {
    paste(mzExe, 'application/x-msdownload', 'tool.exe');
    expect((await screen.findByRole('alert')).textContent).toBe('That paste is not a PNG, JPEG or WebP image.');
    expect(document.querySelector('.tk-image')).toBeNull();
  });

  it('refuses a file whose opening bytes do not match its declared image type', async () => {
    paste(jpeg, 'image/png', 'mismatch.png');
    expect((await screen.findByRole('alert')).textContent).toBe('The pasted file does not match its declared image type.');
    expect(document.querySelector('.tk-image')).toBeNull();
  });

  it('attaches a matching image and submits its verified type', async () => {
    paste(jpeg, 'image/jpeg', 'clip.jpg');
    expect((await screen.findByRole('img')).getAttribute('alt')).toMatch(/^Pasted image Screenshot \d\d:\d\d\.jpg$/);
    expect(screen.queryByRole('alert')).toBeNull();

    const submit = screen.getByRole('button', { name: 'Add' });
    await waitFor(() => expect((submit as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(submit);
    await waitFor(() => expect(createTask).toHaveBeenCalledTimes(1));
    expect(vi.mocked(createTask).mock.calls[0][1].image).toMatchObject({
      type: 'image/jpeg',
    });
  });

  it('leaves plain text pastes alone', () => {
    render(<CaptureBox onClose={() => {}} />);
    fireEvent.paste(document.getElementById('capture-text')!, { clipboardData: { files: [] } });
    expect(screen.queryByRole('alert')).toBeNull();
    expect(document.querySelector('.tk-image')).toBeNull();
  });
});
