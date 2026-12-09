import { fireEvent, render, screen, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import { json, refusal, signedIn } from '../test/fakeApi';
import { BucketLinksSection } from './BucketLinks';

// What is linked to a bucket (PLAN Goal T), shown as the node answers it.

const LINKS = {
  bucket: 'citydeep',
  arn: 'arn:aws:s3:::citydeep',
  objects_arn: 'arn:aws:s3:::citydeep/*',
  policies: [
    {
      name: 'citydeep-rw',
      built_in: false,
      statements: [
        { index: 0, sid: 'List', effect: 'Allow', actions: ['s3:ListBucket'], resources: ['arn:aws:s3:::citydeep'], conditional: false, bucket: true, objects: 'none' },
        { index: 2, effect: 'Deny', actions: ['s3:DeleteObject'], resources: ['arn:aws:s3:::citydeep/*'], conditional: true, bucket: false, objects: 'all' },
      ],
    },
    { name: 'cluster-admin', built_in: true, statements: [{ index: 0, effect: 'Allow', actions: ['s3:*', 'admin:*'], resources: ['*'], conditional: false, bucket: true, objects: 'all' }] },
  ],
  roles_included: true,
  roles: [{ name: 'citydeep-role', policies: ['citydeep-rw'] }],
  groups_included: false,
  groups: [],
  users_included: true,
  users: [
    { name: 'direct', disabled: false, roles: ['citydeep-role'], groups: [] },
    { name: 'viagroup', disabled: true, roles: [], groups: [] },
  ],
};

function open() {
  fireEvent.click(screen.getByRole('button', { name: 'Linked to' }));
}

describe('what is linked to a bucket', () => {
  it('shows the policies with their statements, the roles and users, and says which parts may not be seen', async () => {
    const api = signedIn({ 'GET /buckets/citydeep/links': () => json(200, LINKS) });
    render(<BucketLinksSection bucket="citydeep" />);
    // Asked for only when opened.
    expect(api.callsTo('GET', '/buckets/citydeep/links')).toHaveLength(0);
    open();

    const policy = (await screen.findByRole('link', { name: 'citydeep-rw' })).closest('li') as HTMLElement;
    expect(within(policy).getByText(/s3:ListBucket on the bucket \(List\)/)).toBeTruthy();
    expect(within(policy).getByText(/s3:DeleteObject on every object/)).toBeTruthy();
    expect(within(policy).getByText(/when its conditions hold/)).toBeTruthy();
    expect(screen.getByText('built-in')).toBeTruthy();
    expect(screen.getByRole('link', { name: 'citydeep-role' }).getAttribute('href')).toBe('#/roles/citydeep-role');
    expect(screen.getByRole('link', { name: 'direct' }).getAttribute('href')).toBe('#/users/direct');
    expect(screen.getByText('disabled')).toBeTruthy();
    // Groups may not be listed by this caller: said, not guessed.
    expect(screen.getByRole('heading', { name: 'Groups' }).nextElementSibling?.textContent).toBe('Not shown: you may not list them.');
  });

  it('says why when the caller may not see it', async () => {
    signedIn({ 'GET /buckets/citydeep/links': () => refusal(403, 'AccessDenied', 'Access denied') });
    render(<BucketLinksSection bucket="citydeep" />);
    open();
    expect(await screen.findByRole('alert')).toBeTruthy();
  });
});
