# Google Play data safety: answers to change for the China move

Status: checklist for the owner. Change the Play Console form on the day the new privacy policy
goes live (December 22, 2026), not before. Source: the "Information we collect" and "Service
providers" tables in `internal/httpapi/legal/en/privacy.html` (December 8, 2026).

Play Console → App content → Data safety → Edit.

## Data collection and security

- [ ] **Does your app collect or share any of the required user data types?** Yes (unchanged).
- [ ] **Is all of the user data collected by your app encrypted in transit?** Yes. HTTPS to the
      Service, and signed, encrypted HTTPS between the China servers and the US relay.
- [ ] **Do you provide a way for users to request that their data is deleted?** Yes: in the app
      (Settings) and at `https://suki.zhiyuwujie.top/legal/delete-account`.

## Data types (collected; check each one is ticked)

| Play category → type | From the policy table | Purposes |
|---|---|---|
| Personal info → Name | Account: name; Google sign-in name | App functionality, Account management |
| Personal info → Email address | Account: email; failed sign-in log | App functionality, Account management, Fraud prevention, security and compliance |
| Personal info → User IDs | Google / WeChat identifiers, invite code | Account management |
| Personal info → Sexual orientation | Profile: who you're looking for (optional) | App functionality, Personalization |
| Personal info → Political or religious beliefs | Profile: religion, political views (optional) | App functionality, Personalization |
| Personal info → Other info | Birthdate, gender, pronouns, job, education, height, habits, children, languages, interests | App functionality, Personalization |
| Financial info → Purchase history | Credits: what you bought and when | App functionality |
| Location → Approximate location | City you type, looked up to approximate coordinates (no GPS) | App functionality |
| Messages → Other in-app messages | Conversations with Suki and with matches | App functionality, Personalization, Fraud prevention, security and compliance (moderation) |
| Photos and videos → Photos | Profile photos; face-check selfie (not kept) | App functionality, Fraud prevention, security and compliance |
| App activity → App interactions | Accepted/declined introductions, date plans | App functionality, Personalization |
| App activity → Other user-generated content | Profile text, prompts, buddy posts, post-date feedback, reports | App functionality, Fraud prevention, security and compliance |
| Device or other IDs | Push notification token | App functionality |

- [ ] **Audio:** not collected (Suki's voice is generated from her reply text; nothing is
      recorded from the user). Leave unticked.

## Data shared with third parties

- [ ] **Shared: yes** for Messages, Photos, Personal info (profile details) and Other
      user-generated content. The recipient is now **Tencent Cloud (Hunyuan via TokenHub)**, the
      AI model provider in China, replacing Alibaba Cloud (Qwen) and Fish Audio. If the form's
      service-provider exemption is relied on instead, record that decision here.
- [ ] Remove any note that mentions Fish Audio, Qwen/Alibaba Cloud AI, or AWS hosting/storage.
- [ ] Play has no question about the country of processing. That data is stored and processed in
      mainland China (Alibaba Cloud, Hangzhou), with some passing through the US relay, is
      disclosed in the privacy policy, which the form links to.

## Privacy policy URL

- [ ] Set it to `https://suki.zhiyuwujie.top/legal/privacy`. The old
      `https://match.heros-agent.space/legal/privacy` will 301 there after cutover, and Play
      prefers a URL that doesn't redirect.
- [ ] Check the store listing's privacy policy URL (Store presence → Main store listing) matches.
