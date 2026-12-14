package api

// The writable half of the agent profile surface (ADR-0030): the POST/PATCH
// routes mounted beside the M2 listing in RegisterConversations.
//
// Two things are deliberately not CLIENT-writable here:
//
//   - permission_mode. No body member names it (unknown fields are a 400).
//     'ask' is the column default and the only mode an unverified launcher may
//     have (04-agent-runtime.md "Permission policy", ADR-0009);
//     preapproved_within_sandbox needs sandbox evidence for that launcher,
//     which lives in docs/compatibility/, not in a request body. The one place
//     the route itself resolves a mode is ADR-0069's never-asks launcher, below.
//   - the workspace / commit axes. They are separate grant decisions with
//     separate evidence.
//
// What IS writable is the APM pin: all three columns at once (a locked pin —
// the operator recorded a digest), just the ref + target (an UNLOCKED pin,
// ADR-0054 amendment 2 — the digest is the operator's to record through the
// lock flow), or all three cleared (the clear). A package ref with no recorded
// lock digest stages whatever the upstream points at today (probe A5b), so a
// pin that is not locked is not a partial success — it is a launch-time refusal
// for somebody else's conversation. The store refuses the partial shapes and
// the handler does the same, before either touches a database.
//
// One launch axis the route does resolve, because nobody else can (ADR-0069
// amendment 2026-11-11): a launcher whose registry entry names no verified
// prompting mode can never honour `ask`, and every turn of an `ask` profile on
// it fails closed at launch. Such a profile is created in
// `autonomous_within_sandbox` + `sandbox_enforcement=required` — and only by
// the organization admin, who IS the operator in this deployment. The mode is
// still never a request-body field (`AgentProfileCreateInput` resolves it
// server-side, and DecodeJSON refuses unknown members); the pair rule is the
// store's and the database's again.

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/dbirks/communication/internal/agent/acp"
)

// Profile write errors: the api-side sentinels the store adapter maps onto. The
// 404-vs-403 rule is the conversation surface's (ADR-0014 §3): a profile in
// another organization does not exist, a profile you can see but not write is
// 403.
var (
	ErrProfileNotFound  = errors.New("api: agent profile not found")
	ErrProfileForbidden = errors.New("api: agent profile write not allowed")
	ErrProfileConflict  = errors.New("api: agent profile name already exists")
	// ErrProfileVersionConflict is ADR-0058's optimistic-concurrency refusal: a
	// profile write carried a version the profile's row no longer has, so the
	// write must not land and the caller must re-read the version history.
	ErrProfileVersionConflict = errors.New("api: agent profile version conflict")
	// ErrProfileValidation covers every named 422 in this file; the code travels
	// inside *AgentProfileProblemError when there is one.
	ErrProfileValidation = errors.New("api: agent profile request failed validation")
	// ErrAgentProfileVersionNotFound answers a version read that named no such
	// version of one profile (ADR-0058): the profile itself would answer not-found
	// first (cross-organization profiles are invisible, ADR-0014 §3); this is the
	// second arm for "the profile exists and is visible and this version does not".
	ErrAgentProfileVersionNotFound = errors.New("api: agent profile version not found")
)

// AgentProfileProblemError is a 422 that names its ADR-0030 code, so a client
// switches on `apm_pin_incomplete` rather than on a sentence. It unwraps to
// ErrProfileValidation, so a handler that only understands the sentinel still
// maps it correctly.
type AgentProfileProblemError struct {
	Code   string
	Detail string
}

func (e *AgentProfileProblemError) Error() string {
	if e == nil {
		return "api: agent profile request failed validation"
	}
	return "api: agent profile request failed validation (" + e.Code + "): " + e.Detail
}

func (e *AgentProfileProblemError) Unwrap() error { return ErrProfileValidation }

// ADR-0030's named codes, re-declared here because the handler can refuse a
// partial triple without a database round trip. The store enforces the same
// names; adding one is additive, renaming one is not.
const (
	ProfileCodeAPMIncomplete = "apm_pin_incomplete"
	ProfileCodeNameInvalid   = "profile_name_invalid"
	ProfileCodeLauncherBad   = "launcher_id_invalid"
	// ProfileCodeModelInvalid: model (ADR-0068) breaks the 200-character
	// column CHECK.
	ProfileCodeModelInvalid = "profile_model_invalid"
	// ProfileCodePermissionModeInvalid: a version restore's snapshot names a
	// permission mode the product does not record, or
	// autonomous_within_sandbox without sandbox_enforcement 'required'
	// (ADR-0069).
	ProfileCodePermissionModeInvalid = "permission_mode_invalid"
	// ProfileCodeLauncherNeedsOperator: the launcher has no verified prompting
	// mode, so its profile can only run autonomous_within_sandbox — a mode the
	// operator declares, and a caller without the organization's library role is
	// not the operator (ADR-0069 amendment 2026-11-11).
	ProfileCodeLauncherNeedsOperator = "launcher_needs_operator"
)

// ProfileModeOsUser is ADR-0096 § 2 (L-D2)'s local execution policy, labelled
// "Runs as your OS user": the agent process runs as the same OS user as
// Communication, with that user's filesystem reach. It is a value of the
// PERMISSION axis, never a relabelled sandbox_enforcement mode (§ 2.5), and it
// is refused by everything that is not the local profile (§ 2.4). This package
// names it so the refusal below is about a named value, not a string literal.
const ProfileModeOsUser = "os_user"

// osUserLocalOnlyDetail is guard 1's sentence (ADR-0096 § 2.4). One spelling, so
// the handler's own refusal and the store's coded refusal say the same thing.
const osUserLocalOnlyDetail = "os_user is only available in communication local " +
	"(ADR-0096 § 2.4): the mode claims your own account's reach, and a team " +
	"deployment does not have one operator to accept that."

// profileDeployment is what the create route must know about the server it runs
// on, and must never learn from a request body: the pair this deployment resolves
// for a launcher that cannot prompt, and the ADR-0096 § 2.4 fact beside it that
// says whether `os_user` is honest HERE.
type profileDeployment struct {
	// Local is ADR-0096 § 2.4's deployment fact.
	Local bool
	// NeverAsksMode/NeverAsksEnforcement are the pair recorded for a launcher with
	// no verified prompting mode. A deployment resolves this and nothing else in a
	// create; the team answer is ADR-0069's amendment pair, the local answer (from
	// L2-B2, where the local worker's own enforcement travels with it) is
	// `os_user` + that worker's axis.
	NeverAsksMode        string
	NeverAsksEnforcement string
}

// profileDeploymentReporter is the seam the create route reads its deployment
// facts through: an OPTIONAL interface on the profile store, the one object this
// route already consults that is built per deployment. Under every production
// writer today nothing implements it, so the answer is `teamProfileDeployment()`
// — not local, ADR-0069's pair — and a body naming either axis is still a 400.
// L2-B2, which adds api.Config.LocalProfile, is the code that makes a real store
// report otherwise; until then the only store that reports otherwise is a test
// one, which is exactly what makes the guard below testable through the route
// rather than around it.
type profileDeploymentReporter interface {
	ProfileDeployment() profileDeployment
}

// teamProfileDeployment is the honest default: a team replica, resolving the
// never-asks launcher to the only autonomous mode that claims a boundary.
func teamProfileDeployment() profileDeployment {
	return profileDeployment{
		NeverAsksMode:        "autonomous_within_sandbox",
		NeverAsksEnforcement: "required",
	}
}

// profileDeploymentOf reads the deployment facts for a create, defaulting to the
// team answer when the store carries none.
func profileDeploymentOf(profiles ProfileStore) profileDeployment {
	if reporter, ok := profiles.(profileDeploymentReporter); ok {
		return reporter.ProfileDeployment()
	}
	return teamProfileDeployment()
}

// resolveProfileCreate is the create route's whole deployment-side decision in ONE
// function: resolve the two server-owned axes for this body, then refuse the pair
// this deployment cannot record honestly. Folding them is deliberate — the
// resolution is the only thing that can ever produce an `os_user` create, so the
// branch that resolves and the branch that refuses belong to one another, and a
// route test that drives this function drives both. See
// TestAgentProfileOsUserRefusedOnTeamDeployment, which mounts the real POST route
// over a store that resolves `os_user` while reporting a non-local deployment: the
// refusal is what the route answers, so deleting it is a failing test.
func (h *cnvHandlers) resolveProfileCreate(in *AgentProfileCreateInput) *AgentProfileProblemError {
	d := profileDeploymentOf(h.profiles)
	in.Local = d.Local
	if launcherNeverAsks(in.LauncherID) {
		in.PermissionMode = d.NeverAsksMode
		in.SandboxEnforcement = d.NeverAsksEnforcement
	}
	return profileLocalModeRefusal(*in)
}

// profileLocalModeRefusal is guard 1's refusal (ADR-0096 § 2.4): a resolved
// os_user pair is honest only on a local deployment, so the team server refuses it
// before the write rather than letting the store's refusal arrive as a database
// error. Nothing in this package RESOLVES os_user today — the deployment seam
// above answers the team pair for every real store, and `Local` is false for every
// team request — which is exactly why the refusal is written down rather than left
// to absence: the day the local wiring lands (L2-B2/L2-B3), this is the branch
// that stays.
func profileLocalModeRefusal(in AgentProfileCreateInput) *AgentProfileProblemError {
	if in.PermissionMode != ProfileModeOsUser || in.Local {
		return nil
	}
	return &AgentProfileProblemError{Code: ProfileCodePermissionModeInvalid, Detail: osUserLocalOnlyDetail}
}

// CollectionCodeRevisionInvalid — ADR-0084's attachment refusal — is declared in
// apm_collections.go with the collection surface's own codes and REUSED here,
// because it arrives on a PROFILE route: a profile named a collection revision
// that is a draft, does not exist, or lives in another organization. One code,
// one spelling, whichever route answered.

// launcherNeverAsks reports whether the launcher registry says this launcher
// cannot be made to prompt — the entry exists and names no asking mode
// (`AskModeID == ""`, internal/agent/acp/launchers.go, observed in
// docs/compatibility/ACP.md). An id the registry does not carry is NOT "never
// asks": absence is not evidence, and a profile naming an unknown launcher
// keeps today's `ask` default and the launch gate's own refusal.
func launcherNeverAsks(launcherID string) bool {
	l, ok := acp.LookupLauncher(launcherID)
	return ok && l.AskModeID == ""
}

// AgentProfileCreateInput is POST /api/v1/agent-profiles' body.
type AgentProfileCreateInput struct {
	Name       string `json:"name"`
	LauncherID string `json:"launcher_id"`
	// Model is the optional pinned display model (ADR-0068): the "gpt-5" a
	// transcript divider renders after the profile name. Absent or "" names
	// no model (the harness default).
	Model string `json:"model,omitempty"`
	// APMCollectionPins (ADR-0084) is the optional ordered attachment list a
	// profile may be created with. Every entry names a PUBLISHED revision of one of
	// this organization's collections, and the store refuses one that does not: an
	// attachment is the statement that a human published this bundle, and only
	// publishing makes that true. What a create still cannot do is record a
	// DIGEST — a profile created with collections is an UNLOCKED pin (ADR-0054
	// amendment 2), refused at launch until an operator locks the flattened set.
	APMCollectionPins []APMCollectionPin `json:"apm_collections,omitempty"`
	// VisualsEnabled (ADR-0097 § 2) is the optional visuals opt-in a profile may
	// be CREATED with: absent or false is migration 00043's column default — a
	// team profile is born opted out, and enabling the tool is an explicit act
	// that lands its own `agent_profile.visuals.changed` audit row. The create
	// route's library-role gate covers it exactly like every other member.
	VisualsEnabled bool `json:"visuals_enabled,omitempty"`
	// PermissionMode and SandboxEnforcement are NOT request-body fields
	// (`json:"-"` plus DecodeJSON's DisallowUnknownFields: a body naming either
	// is a 400, exactly as it was before they existed). They are the launch axes
	// the HANDLER resolved for this request — autonomous_within_sandbox +
	// required for a launcher with no verified prompting mode, empty (the column
	// defaults) for every other launcher — carried to the store, which re-checks
	// the pair and the caller's role (ADR-0069 amendment 2026-11-11).
	PermissionMode     string `json:"-"`
	SandboxEnforcement string `json:"-"`
	// Local is ADR-0096 § 2.4's deployment fact — is this server `communication
	// local`? — and it is NOT a request-body field either. It exists so the create
	// write can say what the deployment is, which no launcher, name or caller role
	// implies: the route copies its own deployment answer into it
	// (resolveProfileCreate) and the store re-checks it, so the refusal of `os_user`
	// is a stated rule rather than an accident of which handler resolved the mode.
	// The seam answers "team" for every production store today; the local wiring
	// arrives with L2-B2.
	Local bool `json:"-"`
}

// AgentProfileAPMPatch is PATCH /api/v1/agent-profiles/{profileId}'s body. A nil
// pointer means the member was absent; the three members are set together or
// cleared together (nil or empty), and any other shape is 422.
type AgentProfileAPMPatch struct {
	APMPackageRef *string `json:"apm_package_ref"`
	APMTarget     *string `json:"apm_target"`
	APMLockDigest *string `json:"apm_lock_digest"`
	// Version is the optimistic-concurrency token (ADR-0058): the profile
	// version the caller last saw, which the write must match or answer 409.
	// Optional because a client that never saw a version writes without a CAS
	// check — the server still bumps and journals every write — but a client
	// that does carry one must carry the right one.
	Version *int `json:"version"`
	// Model (ADR-0068) follows the absent-means-nothing rule of this body:
	// absent leaves the current pin alone, "" clears it, a value sets it.
	// It rides the same version bump as the APM triple — a pin is a state,
	// never a delta.
	Model *string `json:"model"`
	// APMCollectionPins (ADR-0084) follows this body's absent-means-nothing rule,
	// with the model's twist: absent leaves the stored list alone, a list
	// (including `[]`, the clear) replaces it. CHANGING the list clears
	// apm_lock_digest exactly like changing the ref does — the digest is sha256 of
	// the lock for ONE dependency list, so once the list moves the recorded digest
	// describes a context this profile no longer resolves. A body that carries both
	// a changed list and a digest gets the digest DROPPED, not stored: the clearing
	// is the server's rule, not a client courtesy.
	APMCollectionPins *[]APMCollectionPin `json:"apm_collections"`
	// VisualsEnabled (ADR-0097 § 2) follows the MODEL's absent-means-nothing
	// rule, not the triple's: absent leaves the stored flag alone (a body
	// carrying ONLY `visuals_enabled` is not a statement about the pin), a value
	// sets it. Setting it to false is the real opt-out: the same transaction
	// that lands the off value revokes the profile's live visuals tokens
	// (ADR-0097 § 2), and every change of the flag writes its own audit row,
	// `agent_profile.visuals.changed`, with previous value, new value and actor.
	// A profile that may not show visuals cannot be minted a token: the flag is
	// the whole authority for the tool.
	VisualsEnabled *bool `json:"visuals_enabled"`
}

// apmcPinsShape is the handler's fast refusal on an attachment list: an id that
// is not an id, a revision below 1, or one collection attached twice. Which
// revision is PUBLISHED is not answerable here — that is the store's query and
// the store's refusal with the same code — so passing this gate does not mean the
// write lands, but failing it means the request never touched a database.
func apmcPinsShape(w http.ResponseWriter, pins []APMCollectionPin) ([]APMCollectionPin, bool) {
	seen := map[string]bool{}
	for i, p := range pins {
		if !validUUID(p.CollectionID) {
			profProblem(w, CollectionCodeRevisionInvalid,
				"attachment "+strconv.Itoa(i+1)+": collection_id must be an APM collection id.")
			return nil, false
		}
		if p.Revision < 1 {
			profProblem(w, CollectionCodeRevisionInvalid,
				"attachment "+strconv.Itoa(i+1)+": a collection revision is 1 or higher.")
			return nil, false
		}
		if seen[p.CollectionID] {
			profProblem(w, CollectionCodeRevisionInvalid,
				"attachment "+strconv.Itoa(i+1)+": collection "+p.CollectionID+" is attached twice; one attachment carries the order.")
			return nil, false
		}
		seen[p.CollectionID] = true
	}
	return pins, true
}

// apmPinComplete is the all-or-nothing rule as the handler states it. The store
// re-checks it (it must: it is the last thing between a request and the column).
// A pin is either all three set (locked — the operator recorded a digest), just
// the ref + target (unlocked, ADR-0054 amendment 2 — the digest is the
// operator's to record through the lock flow), or all three cleared (the clear).
// Any other shape is a half pin and is 422.
//
// A body that carries `apm_collections` (ADR-0084) DEFERS the question, including
// its empty form: whether the resulting profile has a target is a fact about the
// ROW (a list-only body keeps the stored ref and target), and a handler that
// guessed from the body alone would refuse writes the store considers complete —
// the opposite failure of the half pin this function exists to catch early. The
// store sees the row and refuses a resulting half pin with the same code.
func apmPinComplete(in AgentProfileAPMPatch) bool {
	if in.APMCollectionPins != nil {
		return true
	}
	hasRef := in.APMPackageRef != nil && *in.APMPackageRef != ""
	hasTarget := in.APMTarget != nil && *in.APMTarget != ""
	hasDigest := in.APMLockDigest != nil && *in.APMLockDigest != ""
	switch {
	case !hasRef && !hasTarget && !hasDigest:
		return true // the clear
	case hasRef && hasTarget:
		return true // locked (all three) or unlocked (ref + target, digest optional)
	default:
		return false // partial
	}
}

// --- handlers -----------------------------------------------------------

func (h *cnvHandlers) createProfile(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	var body AgentProfileCreateInput
	if err := DecodeJSON(r, &body); err != nil {
		h.badRequest(w, r, err)
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	if body.Name == "" || len(body.Name) > cnvMaxTitleLen {
		profProblem(w, ProfileCodeNameInvalid, "name is required and must be at most 200 characters.")
		return
	}
	if !cnvLauncherPattern.MatchString(body.LauncherID) {
		profProblem(w, ProfileCodeLauncherBad,
			"launcher_id must match ^[a-z0-9][a-z0-9_-]{0,63}$ — a launcher registry id, never a command line.")
		return
	}
	body.Model = strings.TrimSpace(body.Model)
	if len(body.Model) > 200 {
		profProblem(w, ProfileCodeModelInvalid, "model must be at most 200 characters.")
		return
	}
	if body.APMCollectionPins != nil {
		pins, ok := apmcPinsShape(w, body.APMCollectionPins)
		if !ok {
			return
		}
		body.APMCollectionPins = pins
	}
	if !c.IsOrgAdmin {
		// A never-asks launcher is refused with its OWN reason before the generic
		// library-role 403: "you need the library role" is true of every write,
		// while the fact the caller needs is that even the library role would only
		// land a profile that runs autonomously (ADR-0069 amendment 2026-11-11).
		// A prompting launcher keeps the 403 unchanged.
		if launcherNeverAsks(body.LauncherID) {
			h.profileDenied(w, r, c, "", "profile.create",
				"the launcher has no verified prompting mode: only the organization's admin may declare autonomous_within_sandbox")
			profProblem(w, ProfileCodeLauncherNeedsOperator,
				"This launcher has no verified prompting mode, so its profile can only run autonomous_within_sandbox — a mode the organization's admin (the operator) declares, not a member (ADR-0069). Ask an admin to create this profile, or choose a launcher that asks before acting.")
			return
		}
		h.profileDenied(w, r, c, "", "profile.create", "the library role is required")
		WriteProblem(w, http.StatusForbidden, "Forbidden",
			"Creating an agent profile requires the organization's library role.")
		return
	}
	// ADR-0069 amendment 2026-11-11: the admin clicking `New profile` IS the
	// operator, and `ask` on a launcher that cannot prompt is a profile whose
	// every turn fails closed. Resolve the honest pair here, server-side, and apply
	// ADR-0096 § 2.4's guard to whatever this deployment resolved — one call, because
	// the resolution is the only thing that can make the guard matter. The store
	// re-checks the pair and the role, and migrations 00025/00044's CHECKs are the
	// backstop under both.
	if problem := h.resolveProfileCreate(&body); problem != nil {
		// The audit row BEFORE the document, on the same rule as
		// launcher_needs_operator above (ADR-0014 §3: a refused write leaves a row).
		// profileFail's problem arm answers and returns without writing one, and the
		// store never saw this request, so the route names its own reason — otherwise
		// this would be the only coded profile refusal nobody can find in the audit.
		h.profileDenied(w, r, c, "", "profile.create", "os_user is refused on a non-local deployment")
		h.profileFail(w, r, c, "", "profile.create", problem)
		return
	}
	profile, err := h.profiles.CreateAgentProfile(r.Context(), c, body)
	if err != nil {
		h.profileFail(w, r, c, "", "profile.create", err)
		return
	}
	WriteJSON(w, http.StatusCreated, profile)
}

func (h *cnvHandlers) patchProfile(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	profileID := r.PathValue("profileId")
	var body AgentProfileAPMPatch
	if err := DecodeJSON(r, &body); err != nil {
		h.badRequest(w, r, err)
		return
	}
	if !apmPinComplete(body) {
		profProblem(w, ProfileCodeAPMIncomplete,
			"an apm pin is either all three set (locked) or just the ref and target (unlocked); a partial pin is refused.")
		return
	}
	// ADR-0084's attachment list follows this body's absent-means-nothing rule:
	// `apm_collections` present (even as []) replaces the stored list, absent
	// leaves it alone. Whether each entry names a PUBLISHED revision of one of
	// this organization's collections is the store's question — it is a database
	// fact, not a shape — and a body naming a draft or a foreign collection is
	// refused there with apm_collection_revision_invalid. What IS refused here is
	// a body whose list cannot be a list at all: a malformed id or a revision
	// below 1 is a 422 before anything reads a row.

	if body.Model != nil {
		model := strings.TrimSpace(*body.Model)
		body.Model = &model
		if len(model) > 200 {
			profProblem(w, ProfileCodeModelInvalid, "model must be at most 200 characters.")
			return
		}
	}
	if body.APMCollectionPins != nil {
		pins, ok := apmcPinsShape(w, *body.APMCollectionPins)
		if !ok {
			return
		}
		body.APMCollectionPins = &pins
	}
	if !validUUID(profileID) {
		h.profileDenied(w, r, c, profileID, "profile.update", "malformed profile id")
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such agent profile.")
		return
	}
	profile, err := h.profiles.PatchAgentProfileAPM(r.Context(), c, profileID, body)
	if err != nil {
		h.profileFail(w, r, c, profileID, "profile.update", err)
		return
	}
	WriteJSON(w, http.StatusOK, profile)
}

// --- profile version history (ADR-0058) ---------------------------------

// listAgentProfileVersions is GET /api/v1/agent-profiles/{profileId}/versions:
// the profile's version history, oldest first — the answer the app-shell's
// version panel renders. Read-only; any member of the owning organization may
// ask, and an invisible subject (another organization) is not-found.
func (h *cnvHandlers) listAgentProfileVersions(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	profileID := r.PathValue("profileId")
	if !validUUID(profileID) {
		h.profileDenied(w, r, c, profileID, "profile.version.list", "malformed profile id")
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such agent profile.")
		return
	}
	items, err := h.profiles.ListAgentProfileVersions(r.Context(), c, profileID)
	if err != nil {
		switch {
		case errors.Is(err, ErrProfileNotFound):
			h.profileDenied(w, r, c, profileID, "profile.version.list",
				"no such agent profile, or it is not in your organization")
			WriteProblem(w, http.StatusNotFound, "Not Found", "No such agent profile.")
		default:
			h.serverError(w, r, cnvTarget{action: "profile.version.list"}, err)
		}
		return
	}
	if items == nil {
		items = []AgentProfileVersion{}
	}
	WriteJSON(w, http.StatusOK, AgentProfileVersionList{Items: items})
}

// getAgentProfileVersion is GET /api/v1/agent-profiles/{profileId}/versions/{version}:
// one frozen version of one profile. The version is a key into the append-only
// history, not a mutable row; a version no profile carried answers not-found.
func (h *cnvHandlers) getAgentProfileVersion(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	profileID := r.PathValue("profileId")
	versionText := r.PathValue("version")
	version, err := strconv.Atoi(versionText)
	if !validUUID(profileID) || err != nil || version < 1 {
		h.profileDenied(w, r, c, profileID, "profile.version.get", "malformed profile id or version")
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such agent profile version.")
		return
	}
	versionRow, err := h.profiles.GetAgentProfileVersion(r.Context(), c, profileID, version)
	if err != nil {
		switch {
		case errors.Is(err, ErrProfileNotFound), errors.Is(err, ErrAgentProfileVersionNotFound):
			h.profileDenied(w, r, c, profileID, "profile.version.get",
				"no such agent profile, or it is not in your organization")
			WriteProblem(w, http.StatusNotFound, "Not Found", "No such agent profile version.")
		default:
			h.serverError(w, r, cnvTarget{action: "profile.version.get"}, err)
		}
		return
	}
	if versionRow.Version != version {
		h.profileDenied(w, r, c, profileID, "profile.version.get", "no such agent profile version")
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such agent profile version.")
		return
	}
	WriteJSON(w, http.StatusOK, versionRow)
}

// restoreProfileVersion is POST /api/v1/agent-profiles/{profileId}/versions/{version}/restore
// (ADR-0058): "restore version n" is a new write whose snapshot equals version n's
// snapshot and lands as the profile's next version — history is append-only, so the
// restore gains a version rather than rewriting one, and the version it restored from
// becomes readable again as the state the new version froze. The write carries the
// caller's current optimistic token, so a concurrent write between the read and the
// write refuses with 409 and the client re-reads.
func (h *cnvHandlers) restoreProfileVersion(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(w, r)
	if !ok {
		return
	}
	profileID := r.PathValue("profileId")
	versionText := r.PathValue("version")
	version, err := strconv.Atoi(versionText)
	if !validUUID(profileID) || err != nil || version < 1 {
		h.profileDenied(w, r, c, profileID, "profile.version.restore", "malformed profile id or version")
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such agent profile version.")
		return
	}
	profile, newVersion, err := h.profiles.RestoreAgentProfileVersion(r.Context(), c, profileID, version)
	if err != nil {
		h.profileFail(w, r, c, profileID, "profile.version.restore", err)
		return
	}
	_ = newVersion
	WriteJSON(w, http.StatusOK, profile)
}

// --- shared plumbing ----------------------------------------------------

// cnvLauncherPattern is agent_profiles.launcher_id's CHECK, restated so a
// malformed id is a named 422 rather than a database error.
var cnvLauncherPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// profProblemTitle turns a code into the problem title, so the two stable strings
// a client may switch on (`code`, `type`) are derived from one name rather than
// maintained as parallel lists.
func profProblemTitle(code string) string {
	switch code {
	case ProfileCodeAPMIncomplete:
		return "Incomplete APM Pin"
	case ProfileCodeNameInvalid:
		return "Invalid Profile Name"
	case ProfileCodeLauncherBad:
		return "Invalid Launcher Id"
	case ProfileCodeModelInvalid:
		return "Invalid Profile Model"
	case ProfileCodePermissionModeInvalid:
		return "Invalid Permission Mode"
	case ProfileCodeLauncherNeedsOperator:
		return "Launcher Needs an Operator"
	case CollectionCodeRevisionInvalid:
		return "Collection Revision Not Attachable"
	default:
		return "Validation Failed"
	}
}

// profProblem writes the 422 every profile refusal shares: a Problem document
// plus the ADR-0030 `code` member and the matching stable `type` URI. The code is
// the contract — the prose beside it may change.
func profProblem(w http.ResponseWriter, code, detail string) {
	profProblemStatus(w, http.StatusUnprocessableEntity, code, profProblemTitle(code), detail)
}

func profProblemStatus(w http.ResponseWriter, status int, code, title, detail string) {
	typ := "about:blank"
	if code != "" {
		typ = "https://communication.dev/errors/" + code
	}
	if title == "" {
		title = http.StatusText(status)
	}
	h := w.Header()
	h.Set("Content-Type", ProblemJSON)
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Type   string `json:"type"`
		Title  string `json:"title"`
		Status int    `json:"status"`
		Detail string `json:"detail,omitempty"`
		Code   string `json:"code,omitempty"`
	}{typ, title, status, detail, code})
}

// profileFail maps a profile store error onto the HTTP contract: 404 for a
// profile outside the caller's organization (with the audit row ADR-0014 §3 asks
// for), 403 for a member without the library role, 409 for a taken name, and the
// named 422 for every coded refusal.
func (h *cnvHandlers) profileFail(w http.ResponseWriter, r *http.Request, c Caller, profileID, action string, err error) {
	var problem *AgentProfileProblemError
	if errors.As(err, &problem) {
		profProblem(w, problem.Code, problem.Detail)
		return
	}
	switch {
	case errors.Is(err, ErrProfileNotFound):
		h.profileDenied(w, r, c, profileID, action, "no such agent profile, or it is not in your organization")
		WriteProblem(w, http.StatusNotFound, "Not Found", "No such agent profile.")
	case errors.Is(err, ErrProfileForbidden):
		h.profileDenied(w, r, c, profileID, action, "the library role is required")
		WriteProblem(w, http.StatusForbidden, "Forbidden",
			"Editing an agent profile requires the organization's library role.")
	case errors.Is(err, ErrProfileConflict):
		h.profileDenied(w, r, c, profileID, action, "an agent profile with that name already exists")
		WriteProblem(w, http.StatusConflict, "Conflict",
			"Your organization already has an agent profile with that name.")
	case errors.Is(err, ErrProfileVersionConflict):
		// ADR-0058: the write carried a version the profile's row no longer has;
		// the conflict names what the client expected and what the server now
		// holds, so the client re-reads the history instead of retrying blind.
		h.profileDenied(w, r, c, profileID, action, "the profile version this write expected is stale")
		WriteProblem(w, http.StatusConflict, "Conflict",
			"The agent profile changed since this write was prepared; re-read the version history and retry.")
	default:
		h.serverError(w, r, cnvTarget{action: action}, err)
	}
}

// profileDenied writes the audit row for a refused profile attempt. Profiles are
// organization-scoped, so the row names no project — the org-scoped twin of
// PipelineStore.RecordDenied, which has the same shape (api/pipelines.go).
func (h *cnvHandlers) profileDenied(w http.ResponseWriter, r *http.Request, c Caller, profileID, action, reason string) {
	if h.store != nil {
		if err := h.store.RecordProjectDenied(r.Context(), c, "", action); err != nil {
			h.log(r).ErrorContext(r.Context(), "could not write audit denial",
				slog.String("action", action),
				slog.String("profile_id", profileID),
				slog.String("request_id", RequestIDFrom(r)),
				slog.Any("error", err))
			return
		}
	}
	h.log(r).WarnContext(r.Context(), "agent profile access denied",
		slog.String("action", action),
		slog.String("user_id", c.UserID),
		slog.String("profile_id", profileID),
		slog.String("reason", reason),
		slog.String("request_id", RequestIDFrom(r)))
}
