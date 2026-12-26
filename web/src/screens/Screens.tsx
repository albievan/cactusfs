import { useEffect } from 'react';
import { SETTINGS_PAGES } from '../Layout';
import { routeHref, useRoute } from '../router';
import { AccessScreen } from './AccessScreen';
import { ActivitiesScreen } from './ActivitiesScreen';
import { AuditScreen } from './AuditScreen';
import { BackupsScreen } from './BackupsScreen';
import { BucketsScreen } from './BucketsScreen';
import { ComposerScreen } from './ComposerScreen';
import { EmailSharesScreen } from './EmailShares';
import { ClusterScreen } from './ClusterScreen';
import { GroupsScreen } from './GroupsScreen';
import { ObjectsScreen } from './ObjectsScreen';
import { PoliciesScreen } from './PoliciesScreen';
import { RoleScreen } from './RoleScreen';
import { RolesScreen } from './RolesScreen';
import { SearchScreen } from './SearchScreen';
import { MailSettingsCard } from './MailSettings';
import { NewUserScreen } from './NewUserScreen';
import { SettingsScreen } from './SettingsScreen';
import { SharingSettingsCard } from './SharingSettings';
import { SubBucketSettingsCard } from './SubBucketSettings';
import { TagsScreen } from './TagsScreen';
import { ThrottlingScreen } from './ThrottlingScreen';
import { UploadSettingsCard } from './UploadSettings';
import { TargetsScreen } from './TargetsScreen';
import { UpdatesScreen } from './UpdatesScreen';
import { UserScreen } from './UserScreen';
import { UsersScreen } from './UsersScreen';

interface ScreensProps {
  /**
   * Whether the session was signed in to with a password, as the API says:
   * only then is a password asked for again before every object of a bucket
   * is deleted, and only then is installing a release offered. The API
   * decides; this only chooses what is offered.
   */
  passwordSession?: boolean;
}

/** Chooses the screen that belongs to the place in the address. */
export function Screens({ passwordSession = false }: ScreensProps) {
  const route = useRoute();
  const [section = 'buckets', item] = route.segments;

  switch (section) {
    case 'buckets': {
      if (item === undefined) {
        return <BucketsScreen />;
      }
      const prefix = route.query.get('prefix') ?? '';
      // An object whose details are shown once it is found (PLAN BB.4).
      const open = route.query.get('open') ?? undefined;
      // The key makes a fresh browser, back on its first page, for every prefix.
      return (
        <ObjectsScreen
          key={`${item}\n${prefix}\n${open ?? ''}`}
          bucket={item}
          prefix={prefix}
          open={open}
          passwordSession={passwordSession}
        />
      );
    }
    case 'email-shares':
      // The files sent by email (PLAN AT.14): the caller's own, or every
      // user's for whoever may list them all - the API says which.
      return <EmailSharesScreen />;
    case 'search': {
      const query = route.query.get('q') ?? '';
      // The key makes a fresh search, back on its first page, for every query.
      return <SearchScreen key={query} query={query} />;
    }
    case 'users': {
      if (item !== undefined) {
        return <UserScreen key={item} name={item} />;
      }
      // Queries, not segments (PLAN AP.7): `new` and `keys` are names a user can have.
      if (route.query.has('new')) {
        return <NewUserScreen />;
      }
      const created = route.query.get('created') ?? undefined;
      return <UsersScreen tab={route.query.get('tab') === 'keys' ? 'keys' : 'users'} created={created} />;
    }
    case 'groups':
      return <GroupsScreen />;
    case 'roles':
      return item === undefined ? <RolesScreen /> : <RoleScreen key={item} name={item} />;
    case 'policies':
      return item === 'compose' ? <ComposerScreen /> : <PoliciesScreen />;
    case 'access': {
      const user = route.query.get('user') ?? '';
      // The key makes a fresh form for every user a link fills in.
      return <AccessScreen key={user} user={user} />;
    }
    case 'tags':
      // Tags, Cluster and Updates moved under Settings, Platform (Albie,
      // 2026-12-24): a link made before still leads there.
      return <RedirectTo href={TAGS_HREF} />;
    case 'targets':
      // Targets moved under Settings as Notification (Albie, 2026-12-24):
      // a link made before still leads there.
      return <RedirectTo href={NOTIFICATION_HREF} />;
    case 'cluster':
      return <RedirectTo href={CLUSTER_HREF} />;
    case 'settings':
      // Settings has places of its own (Albie, 2026-12-12): Email, where
      // Settings itself leads, Sub-buckets, Uploads, Sharing (PLAN AT.14), Notification (the targets),
      // and under Platform the nodes' settings, Activities, Backups (ADR-0058), Throttling (ADR-0059), Cluster,
      // Updates and Tags.
      switch (item) {
        case undefined:
        case 'email':
          return (
            <>
              <SettingsTabs current="email" />
              <MailSettingsCard />
            </>
          );
        case 'sub-buckets':
          return (
            <>
              <SettingsTabs current="sub-buckets" />
              <SubBucketSettingsCard />
            </>
          );
        case 'uploads':
          return (
            <>
              <SettingsTabs current="uploads" />
              <UploadSettingsCard />
            </>
          );
        case 'sharing':
          return (
            <>
              <SettingsTabs current="sharing" />
              <SharingSettingsCard />
            </>
          );
        case 'nodes':
          return (
            <>
              <SettingsTabs current="nodes" />
              <SettingsScreen />
            </>
          );
        case 'notification':
          return (
            <>
              <SettingsTabs current="notification" />
              <TargetsScreen />
            </>
          );
        case 'cluster':
          return (
            <>
              <SettingsTabs current="cluster" />
              <ClusterScreen />
            </>
          );
        case 'updates':
          return (
            <>
              <SettingsTabs current="updates" />
              <UpdatesScreen passwordSession={passwordSession} />
            </>
          );
        case 'tags':
          return (
            <>
              <SettingsTabs current="tags" />
              <TagsScreen />
            </>
          );
        case 'activities':
          return (
            <>
              <SettingsTabs current="activities" />
              <ActivitiesScreen />
            </>
          );
        case 'backups':
          return (
            <>
              <SettingsTabs current="backups" />
              <BackupsScreen passwordSession={passwordSession} />
            </>
          );
        case 'throttling':
          return (
            <>
              <SettingsTabs current="throttling" />
              <ThrottlingScreen />
            </>
          );
        default:
          return <NotFound />;
      }
    case 'updates':
      return <RedirectTo href={UPDATES_HREF} />;
    case 'audit':
      return (
        <AuditScreen
          action={route.query.get('action') ?? ''}
          resource={route.query.get('resource') ?? ''}
          after={parseAfter(route.query.get('after'))}
          before={parseAfter(route.query.get('before')) || undefined}
          ascending={route.query.get('order') === 'asc'}
        />
      );
    default:
      return <NotFound />;
  }
}

/** What an address that names no screen shows. */
function NotFound() {
  return (
    <>
      <h1>Not found</h1>
      <p>There is no such screen in the console.</p>
    </>
  );
}

/** Where the Targets screen of before is now: Settings, Notification (#/settings/notification). */
const NOTIFICATION_HREF = routeHref(['settings', 'notification']);
const CLUSTER_HREF = routeHref(['settings', 'cluster']);
const UPDATES_HREF = routeHref(['settings', 'updates']);
const TAGS_HREF = routeHref(['settings', 'tags']);

/**
 * Replaces the address with `href`, which then draws its screen. `href` is a
 * string, so that the effect runs once and not at every render.
 */
function RedirectTo({ href }: { href: string }) {
  useEffect(() => {
    window.location.replace(href);
  }, [href]);
  return null;
}

/**
 * The places of Settings as tabs over its pages, for a phone, whose bar of
 * sections has no room for them; the stylesheet shows them only there.
 */
function SettingsTabs({ current }: { current: string }) {
  return (
    <nav className="settings-tabs" aria-label="Settings pages">
      <ul className="nav nav-pills">
        {SETTINGS_PAGES.map((page) => (
          <li className="nav-item" key={page.segment}>
            <a
              className={page.segment === current ? 'nav-link active' : 'nav-link'}
              href={routeHref(['settings', page.segment])}
              aria-current={page.segment === current ? 'page' : undefined}
            >
              {page.label}
            </a>
          </li>
        ))}
      </ul>
    </nav>
  );
}

function parseAfter(value: string | null): number {
  const after = Number.parseInt(value ?? '', 10);
  return Number.isSafeInteger(after) && after > 0 ? after : 0;
}
