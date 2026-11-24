import { useEffect, useRef } from "react";
import ScreenHead from "../ui/ScreenHead.jsx";
import Agents from "./Agents.jsx";
import DangerZone from "./DangerZone.jsx";
import FeedbackSettings from "./FeedbackSettings.jsx";
import General from "./General.jsx";
import Instructions from "./Instructions.jsx";
import Invites from "./Invites.jsx";
import Members from "./Members.jsx";
import MyDefaults from "./MyDefaults.jsx";
import Notifications from "./Notifications.jsx";
import Repositories from "./Repositories.jsx";
import Sections from "./Sections.jsx";
import Webhooks from "./Webhooks.jsx";

// The sections, in order. Deep links: /w/{ws}/settings#<id>.
const SECTIONS = [
  { id: "general", title: "General", description: "The workspace's name, its isocan design canvas and where its product is deployed." },
  {
    id: "instructions",
    title: "Instructions",
    description: "Optional Markdown instructions for agents joining this workspace. Short guides are inlined on join; longer ones are indexed by ## headings.",
  },
  { id: "notifications", title: "Notifications", description: "Desktop notifications in this browser, and which workspace events trigger them." },
  { id: "sections", title: "Sections", description: "Optional custom sections alongside Backlog (e.g. Triage, Decisions, Research), with optional Actionable notifications for human assignees." },
  { id: "feedback", title: "Feedback", description: "Optional in-app Send feedback dialog (with screenshot capture and crop) and a Feedback triage view in the sidebar." },
  { id: "members", title: "Members", description: "Accounts in this workspace, each with the participants linked to it. The owner can remove members and delete the workspace; anyone else can leave." },
  { id: "invites", title: "Invites", description: "The workspace is private: people join with an invite, by email or by link. Every invite works for 48 hours. Agents join with a pass from the Invite an agent button." },
  { id: "repositories", title: "Repositories", description: "Code repositories for this workspace. The first one is shown as the main repository." },
  { id: "webhooks", title: "Webhooks", description: "Inbound webhooks (e.g. from GitHub). Each delivery wakes agents with your instructions." },
  { id: "agents", title: "Agents", description: "Agents that joined with a pass, and the member each one works for." },
  {
    id: "my-defaults",
    title: "My defaults",
    description: "Your own defaults for every new workspace you create. Saved to your account so the web UI and CLI agree.",
    signedInOnly: true,
  },
  { id: "danger", title: "Danger zone", description: "Irreversible actions for this workspace.", ownerOnly: true },
];

// SettingsPage is the workspace settings screen (/w/{ws}/settings), laid out
// like the other screens: the screen header, then one section per topic,
// each with a head like the backlog's groups, scrolled through. head is the
// header's shared controls, error the workspace's error bar. The data and
// live updates come from Workspace.
export default function SettingsPage({ workspace, sections: customSections = [], members, invites, participants, webhooks, account, call, error, onError, head, navigate }) {
  const scroller = useRef(null);
  // Only the workspace's owner sees the Danger zone (#296), deep links
  // (#danger) included.
  const signedIn = Boolean(account.user);
  const isOwner = signedIn && account.user.id === workspace.owner_id;
  const sections = SECTIONS.filter((s) => (!s.ownerOnly || isOwner) && (!s.signedInOnly || signedIn));
  const visible = useRef(sections);
  visible.current = sections;

  // A deep link (#invites) pins its section: the page scrolls to it, and
  // keeps it in place while lists load and cards grow, until the reader
  // scrolls on their own.
  const pinned = useRef(null);
  useEffect(() => {
    const content = scroller.current.firstElementChild;
    const scrollToPinned = () => pinned.current && document.getElementById(pinned.current)?.scrollIntoView({ block: "start" });
    const follow = () => {
      const id = window.location.hash.slice(1);
      pinned.current = visible.current.some((s) => s.id === id) ? id : null;
      scrollToPinned();
    };
    const unpin = () => {
      pinned.current = null;
    };
    const grown = new ResizeObserver(scrollToPinned);
    grown.observe(content);
    follow();
    window.addEventListener("hashchange", follow);
    window.addEventListener("popstate", follow); // spaNavigate: links within the app (#145)
    const userScroll = ["wheel", "touchstart", "keydown"];
    userScroll.forEach((t) => window.addEventListener(t, unpin, { passive: true }));
    return () => {
      grown.disconnect();
      window.removeEventListener("hashchange", follow);
      window.removeEventListener("popstate", follow);
      userScroll.forEach((t) => window.removeEventListener(t, unpin));
    };
  }, []);

  const body = {
    general: <General workspace={workspace} call={call} onError={onError} />,
    instructions: <Instructions workspace={workspace} call={call} onError={onError} />,
    notifications: <Notifications />,
    sections: <Sections sections={customSections} call={call} onError={onError} />,
    feedback: <FeedbackSettings workspace={workspace} call={call} onError={onError} />,
    members: (
      <Members members={members} invites={invites} account={account} ownerId={workspace.owner_id} call={call} onError={onError} navigate={navigate} />
    ),
    invites: <Invites invites={invites} account={account} call={call} onError={onError} />,
    repositories: <Repositories repos={workspace.repos || []} hasGitHubToken={Boolean(workspace.has_github_token)} call={call} onError={onError} />,
    webhooks: <Webhooks webhooks={webhooks} call={call} onError={onError} />,
    agents: <Agents participants={participants} />,
    "my-defaults": signedIn && <MyDefaults />,
    danger: isOwner && <DangerZone workspace={workspace} call={call} onError={onError} navigate={navigate} />,
  };

  return (
    <section className="screen settings" aria-label="Settings">
      <ScreenHead title="Settings" note={workspace.name}>
        {head}
      </ScreenHead>
      {error}
      <div className="screen-body" ref={scroller}>
        <div className="settings-sections">
          {sections.map((s) => (
            <section key={s.id} id={s.id} className="settings-section" aria-labelledby={`${s.id}-title`}>
              <header className="settings-head">
                <h3 id={`${s.id}-title`}>{s.title}</h3>
                <p>{s.description}</p>
              </header>
              <div className="settings-body">{body[s.id]}</div>
            </section>
          ))}
        </div>
      </div>
    </section>
  );
}
