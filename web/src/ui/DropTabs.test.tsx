import { fireEvent, render, screen, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import { DropTabs, type DropTab } from './DropTabs';

// Tabs that drop down (PLAN BM.1), without a screen.

function tabsOf(made: () => void): DropTab[] {
  return [
    { id: 'one', title: 'One', what: 'the first', summary: <>3 things</>, children: <label>First field <input /></label> },
    {
      id: 'two',
      title: 'Two',
      what: 'the second',
      lazy: true,
      children: (open) => {
        made();
        return (
          <>
            <p>{open ? 'open' : 'closed'}</p>
            <label>
              Second field <input />
            </label>
            <dialog open>
              <button type="button">In a dialog</button>
            </dialog>
            <div role="dialog" aria-label="A question">
              <button type="button">In a question</button>
            </div>
            <div role="alertdialog" aria-label="A warning">
              <button type="button">In a warning</button>
            </div>
          </>
        );
      },
    },
  ];
}

const tab = (name: string) => within(screen.getByRole('group', { name: 'About' })).getByRole('button', { name });

describe('tabs that drop down', () => {
  it('start closed, in a named group, each a disclosure of its panel', () => {
    render(<DropTabs label="About" tabs={tabsOf(() => undefined)} />);
    for (const name of ['One', 'Two']) {
      expect(tab(name).getAttribute('aria-expanded')).toBe('false');
      const panel = document.getElementById(tab(name).getAttribute('aria-controls') ?? '');
      expect(panel?.hidden).toBe(true);
    }
    expect(tab('One').getAttribute('title')).toBe('Show the first');
    expect(screen.queryByRole('region')).toBeNull();
  });

  it('say a closed tab’s summary beside it, and describe the tab by it', () => {
    render(<DropTabs label="About" tabs={tabsOf(() => undefined)} />);
    const summary = document.getElementById(tab('One').getAttribute('aria-describedby') ?? '');
    expect(summary?.textContent).toBe('3 things');
    fireEvent.click(tab('One'));
    expect(tab('One').hasAttribute('aria-describedby')).toBe(false);
    expect(screen.queryByText('3 things')).toBeNull();
  });

  it('open one panel at a time, below the strip, and close the open one when its tab is pressed', () => {
    render(<DropTabs label="About" tabs={tabsOf(() => undefined)} />);
    fireEvent.click(tab('One'));
    expect(tab('One').getAttribute('aria-expanded')).toBe('true');
    expect(tab('One').getAttribute('title')).toBe('Hide the first');
    expect(screen.getByRole('region', { name: 'One' })).toBeDefined();

    fireEvent.click(tab('Two'));
    expect(tab('One').getAttribute('aria-expanded')).toBe('false');
    expect(tab('Two').getAttribute('aria-expanded')).toBe('true');
    expect(screen.getAllByRole('region').map((region) => region.getAttribute('id'))).toEqual([tab('Two').getAttribute('aria-controls')]);

    fireEvent.click(tab('Two'));
    expect(screen.queryByRole('region')).toBeNull();
  });

  it('make a lazy panel only once it is opened, and keep it with what was typed', () => {
    const made = vi.fn();
    render(<DropTabs label="About" tabs={tabsOf(made)} />);
    expect(made).not.toHaveBeenCalled();
    fireEvent.click(tab('Two'));
    expect(made).toHaveBeenCalled();
    expect(screen.getByText('open')).toBeDefined();
    fireEvent.change(screen.getByLabelText('Second field'), { target: { value: 'kept' } });

    fireEvent.click(tab('Two'));
    fireEvent.click(tab('Two'));
    expect((screen.getByLabelText('Second field') as HTMLInputElement).value).toBe('kept');
  });

  it('close on Escape, from the tab or inside the panel, and give the keyboard back to the tab', () => {
    render(<DropTabs label="About" tabs={tabsOf(() => undefined)} />);
    fireEvent.click(tab('One'));
    fireEvent.keyDown(screen.getByLabelText('First field'), { key: 'Escape' });
    expect(tab('One').getAttribute('aria-expanded')).toBe('false');
    expect(document.activeElement).toBe(tab('One'));

    fireEvent.click(tab('One'));
    fireEvent.keyDown(tab('One'), { key: 'Escape' });
    expect(tab('One').getAttribute('aria-expanded')).toBe('false');
  });

  it('leave Escape to a dialog inside, and to what heard it first', () => {
    render(<DropTabs label="About" tabs={tabsOf(() => undefined)} />);
    fireEvent.click(tab('Two'));
    for (const name of ['In a dialog', 'In a question', 'In a warning']) {
      fireEvent.keyDown(screen.getByRole('button', { name }), { key: 'Escape' });
      expect(tab('Two').getAttribute('aria-expanded')).toBe('true');
    }

    const field = screen.getByLabelText('Second field');
    field.addEventListener('keydown', (event) => {
      event.preventDefault();
    });
    fireEvent.keyDown(field, { key: 'Escape' });
    expect(tab('Two').getAttribute('aria-expanded')).toBe('true');
    fireEvent.keyDown(field, { key: 'Enter' });
    expect(tab('Two').getAttribute('aria-expanded')).toBe('true');
  });

  it('leave an Escape that ends the composition of a word to the input method', () => {
    render(<DropTabs label="About" tabs={tabsOf(() => undefined)} />);
    fireEvent.click(tab('One'));
    fireEvent.keyDown(screen.getByLabelText('First field'), { key: 'Escape', isComposing: true });
    expect(tab('One').getAttribute('aria-expanded')).toBe('true');
  });

  it('head each panel with its title, for those who move by headings', () => {
    render(<DropTabs label="About" tabs={tabsOf(() => undefined)} />);
    fireEvent.click(tab('One'));
    const heading = screen.getByRole('heading', { level: 2, name: 'One' });
    expect(heading.classList.contains('visually-hidden')).toBe(true);
    expect(screen.getByRole('region', { name: 'One' }).contains(heading)).toBe(true);
  });

  it('open the tab named to start with', () => {
    render(<DropTabs label="About" tabs={tabsOf(() => undefined)} startOpen="two" />);
    expect(tab('Two').getAttribute('aria-expanded')).toBe('true');
    expect(screen.getByText('open')).toBeDefined();
  });
});
