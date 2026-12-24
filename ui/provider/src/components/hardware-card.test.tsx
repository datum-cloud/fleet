import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { HardwareSpec } from '../lib/server-spec';
import { HardwareCard } from './hardware-card';

// Synthetic hardware only.
const spec: HardwareSpec = {
  lead: '2× Example EX-7313',
  rest: ['32 cores', '256 GiB RAM'],
  title: '',
  search: '',
  sections: { gpus: [], cpu: ['2× Example EX-7313', '32 cores · 64 threads'], memory: ['256 GiB'], storage: [], network: [] },
};
const profile = { name: 'general-purpose-32c-256g', expected: true } as const;

// React reads enter and leave from pointerover and pointerout. jsdom's events carry no pointerType, so set it.
const pointer = (type: 'pointerover' | 'pointerout', target: Element, pointerType = 'mouse') => {
  const event = new MouseEvent(type, { bubbles: true, relatedTarget: type === 'pointerout' ? document.body : null });
  Object.defineProperty(event, 'pointerType', { value: pointerType });
  act(() => { target.dispatchEvent(event); });
};
const enter = (target: Element, pointerType?: string) => pointer('pointerover', target, pointerType);
const leave = (target: Element) => pointer('pointerout', target);
const card = () => screen.queryByTestId('fleet-plugin-hardware-card');
const trigger = (name: string = profile.name) => screen.getAllByTestId('fleet-plugin-server-spec').find((button) => button.textContent === name)!;
const wait = (ms: number) => act(() => { vi.advanceTimersByTime(ms); });

describe('HardwareCard', () => {
  beforeEach(() => { vi.useFakeTimers(); });
  afterEach(() => { cleanup(); vi.useRealTimers(); });

  it('opens after a mouse rests on the name, and closes after it leaves', () => {
    render(<HardwareCard spec={spec} profile={profile} />);
    enter(trigger());
    wait(150);
    expect(card()).toBeNull();
    wait(100);
    expect(card()).not.toBeNull();
    leave(trigger());
    wait(200);
    expect(card()).toBeNull();
  });

  it('ignores a touch resting on it', () => {
    render(<HardwareCard spec={spec} profile={profile} />);
    enter(trigger(), 'touch');
    wait(500);
    expect(card()).toBeNull();
  });

  it('keeps a card the mouse opened when it is clicked, and the pointer leaving does not close it', () => {
    render(<HardwareCard spec={spec} profile={profile} />);
    enter(trigger());
    wait(250);
    fireEvent.click(trigger());
    expect(card()).not.toBeNull();
    leave(trigger());
    wait(500);
    expect(card()).not.toBeNull();
    fireEvent.click(trigger());
    expect(card()).toBeNull();
  });

  it('opens from the keyboard, describes the trigger with the card, and closes on Escape', () => {
    render(<HardwareCard spec={spec} profile={profile} />);
    const button = trigger();
    button.focus();
    fireEvent.keyDown(button, { key: 'Enter' });
    fireEvent.click(button); // A button's Enter is a click.
    expect(card()).not.toBeNull();
    const body = document.getElementById(button.getAttribute('aria-describedby')!);
    expect(body).toHaveTextContent('32 cores · 64 threads');
    fireEvent.keyDown(document.activeElement!, { key: 'Escape' });
    expect(card()).toBeNull();
    expect(button).not.toHaveAttribute('aria-describedby');
  });

  it('tags a match on the BMC\'s report apart from a confirmed one', () => {
    render(<HardwareCard spec={spec} profile={{ name: profile.name, expected: false, bmc: true }} />);
    fireEvent.click(trigger());
    const tag = card()!.querySelector('.fleet-hwcard-tag')!;
    expect(tag).toHaveTextContent('Matches per BMC');
    expect(tag).toHaveAttribute('title', 'Commissioning has not confirmed this hardware yet.');
    cleanup();
    render(<HardwareCard spec={spec} profile={{ name: profile.name, expected: false }} />);
    fireEvent.click(trigger());
    expect(card()!.querySelector('.fleet-hwcard-tag')).toHaveTextContent(/^Matches$/);
    expect(card()!.querySelector('.fleet-hwcard-tag')).not.toHaveAttribute('title');
  });

  it('shows one card at a time', () => {
    render(<><HardwareCard spec={spec} profile={profile} /><HardwareCard spec={spec} profile={{ name: 'gpu-4x-eg48', expected: true }} /></>);
    fireEvent.click(trigger());
    enter(trigger('gpu-4x-eg48'));
    wait(250);
    expect(screen.getAllByTestId('fleet-plugin-hardware-card')).toHaveLength(1);
    expect(card()).toHaveTextContent('gpu-4x-eg48');
  });

  it('opens beside the name when the window has room on its right, else below it', () => {
    render(<HardwareCard spec={spec} profile={profile} />);
    const width = window.innerWidth;
    const at = (right: number) => vi.spyOn(trigger(), 'getBoundingClientRect').mockReturnValue({ right } as DOMRect);
    try {
      Object.defineProperty(window, 'innerWidth', { configurable: true, value: 1280 });
      at(400);
      fireEvent.click(trigger());
      expect(card()).toHaveAttribute('data-side', 'right');
      fireEvent.click(trigger());
      // A phone: no room on the right, and the left would cover the pinned Server column.
      Object.defineProperty(window, 'innerWidth', { configurable: true, value: 430 });
      at(270);
      fireEvent.click(trigger());
      expect(card()).toHaveAttribute('data-side', 'bottom');
    } finally {
      Object.defineProperty(window, 'innerWidth', { configurable: true, value: width });
    }
  });

  it('drops a pending open when it unmounts', () => {
    const { unmount } = render(<HardwareCard spec={spec} profile={profile} />);
    enter(trigger());
    expect(vi.getTimerCount()).toBe(1);
    unmount();
    expect(vi.getTimerCount()).toBe(0);
  });

  it('forgets a pin when another card takes its place, so the pointer leaving closes it again', () => {
    render(<><HardwareCard spec={spec} profile={profile} /><HardwareCard spec={spec} profile={{ name: 'gpu-4x-eg48', expected: true }} /></>);
    fireEvent.click(trigger());
    fireEvent.click(trigger('gpu-4x-eg48'));
    expect(card()).toHaveTextContent('gpu-4x-eg48');
    fireEvent.keyDown(document.activeElement!, { key: 'Escape' });
    enter(trigger());
    wait(250);
    expect(card()).toHaveTextContent(profile.name);
    leave(trigger());
    wait(200);
    expect(card()).toBeNull();
  });
});
