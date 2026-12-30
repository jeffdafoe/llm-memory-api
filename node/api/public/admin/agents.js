// agents.js — Agents list, detail, welcome templates, provider registry
import { ref } from 'vue';
import { useSortable } from './core.js';
import { safeInt } from './util.js';

function useAgents({ api, apiConfirmed, showToast, showConfirm, onEvent, isSuperadmin }) {
    const agents = ref([]);
    const selectedAgent = ref(null);
    const defaultStorageQuota = ref(52428800); // updated from backend on load
    const hostedRealms = ref([]); // available realms from config

    // Sortable table — default sort by agent name
    const agentSort = useSortable(agents, 'agent', 'asc');

    // Provider registry (loaded once from backend)
    const providerRegistry = ref([]);
    const providerRegistryLoaded = ref(false);

    // OpenRouter dynamic model catalog (fetched lazily on first use)
    const openrouterCatalog = ref(null); // null = not fetched, [] = fetched
    const openrouterCatalogLoading = ref(false);

    // Agent detail
    const agentInstructions = ref('');
    const agentInstructionsEditing = ref(false);
    const agentInstructionsExpanded = ref(false);
    const agentInstructionsEditContent = ref('');
    const agentInstructionsSaving = ref(false);
    const agentExpertise = ref([]);
    const agentExpertiseEditing = ref(false);
    const agentExpertiseEditText = ref('');
    const agentExpertiseSaving = ref(false);
    const agentPassphraseConfirming = ref(false);
    const agentNewPassphrase = ref(null);
    const agentNewPassphraseFor = ref(''); // the agent that it belongs to
    // True when viewAgent has loaded the instructions and the expertise. Their
    // Edit buttons wait for it: an editor opened before that starts empty, and
    // saving it would replace what the server has.
    const agentDetailLoaded = ref(false);
    let currentDetailRequest = 0; // goes up when viewAgent starts a load
    const agentProfileEditing = ref(false);
    const agentProfileProvider = ref('');
    const agentProfileModel = ref('');
    const agentProfileApiKey = ref('');
    const agentProfilePersonality = ref('');
    const agentProfileDreamMode = ref('none');
    const agentProfileLearningEnabled = ref(true);
    const agentProfileStorageQuota = ref('');
    const agentProfileRealms = ref([]);
    const agentProfileSaving = ref(false);

    // Cost budgets
    const costBudgetEditing = ref(false);
    const costBudgetDailyValue = ref('');
    const costBudgetMonthlyValue = ref('');
    const costBudgetSaving = ref(false);
    // How many times each agent's budgets were saved from this page, by agent
    // name. Not a ref: the page does not show it. See mergeIntoSelected.
    const costBudgetSaves = {};

    // Usage history
    const agentUsageHistory = ref([]);
    // OpenRouter host ranking (LLM-1229): the live ladders for this agent's
    // model. null = not loaded.
    const providerRank = ref(null);
    const providerRankLoading = ref(false);
    const agentUsageLoading = ref(false);

    // Call detail (modal showing full request/response for a usage row)
    const callDetail = ref(null);
    const callDetailLoading = ref(false);

    // Agent settings (model-specific configuration only)
    const agentSettingsEditing = ref(false);
    const agentSettingsConfig = ref({});
    const agentSettingsSaving = ref(false);

    // Templates
    const welcomeTemplates = ref([]);
    const templateEditing = ref(false);
    const templateEditId = ref(null);
    const templateEditName = ref('');
    const templateEditKind = ref('welcome');
    const templateEditDescription = ref('');
    const templateEditContent = ref('');
    const templateSaving = ref(false);

    // ── Provider registry ────────────────────────────────────────────────────

    async function loadProviderRegistry() {
        if (providerRegistryLoaded.value) return;
        try {
            const data = await api('/admin/providers/registry');
            providerRegistry.value = data.providers;
            providerRegistryLoaded.value = true;
        } catch (err) {
            console.error('Failed to load provider registry:', err);
        }
    }

    // Lazily fetch the full OpenRouter model catalog from the backend cache.
    // Called when OpenRouter is selected as provider. Non-blocking — the dropdown
    // shows static models immediately and adds dynamic ones when the fetch completes.
    async function loadOpenRouterCatalog() {
        if (openrouterCatalog.value !== null || openrouterCatalogLoading.value) return;
        openrouterCatalogLoading.value = true;
        try {
            const data = await api('/admin/providers/openrouter/models');
            openrouterCatalog.value = (data.models || []).map(m => ({
                id: m.id,
                label: m.name || m.id,
                pricing: m.pricing
            }));
        } catch (err) {
            console.error('Failed to load OpenRouter catalog:', err);
            openrouterCatalog.value = [];
        } finally {
            openrouterCatalogLoading.value = false;
        }
    }

    // Return models array for a given provider name: [{ id, label, deprecated }]
    function modelsForProvider(providerName) {
        if (!providerName) return [];
        const provider = providerRegistry.value.find(p => p.name === providerName);
        if (!provider) return [];

        // For OpenRouter, models come entirely from the dynamic catalog
        if (providerName === 'openrouter' && openrouterCatalog.value) {
            return openrouterCatalog.value
                .map(m => {
                    var pricingStr = '';
                    if (m.pricing) {
                        var inp = m.pricing.input != null ? '$' + Number(m.pricing.input).toFixed(2) : '?';
                        var out = m.pricing.output != null ? '$' + Number(m.pricing.output).toFixed(2) : '?';
                        pricingStr = ' (' + inp + '/' + out + ')';
                    }
                    return { id: m.id, label: m.label + pricingStr };
                })
                .sort((a, b) => a.label.localeCompare(b.label));
        }

        return Object.entries(provider.models).map(([id, info]) => ({
            id,
            label: info.label,
            deprecated: info.deprecated || null
        }));
    }

    // Return capabilities object for a given provider + model
    // Default capabilities for OpenRouter models (applied to all models since
    // the registry is fully dynamic — no static model entries to carry caps).
    const openrouterDefaultCaps = {
        temperature: {
            type: 'number', label: 'Temperature',
            description: 'Controls randomness. Lower values are more focused and deterministic, higher values are more creative.',
            default: 0.7, min: 0, max: 2.0, step: 0.1
        },
        max_tokens: {
            type: 'number', label: 'Max Output Tokens',
            description: 'Maximum number of tokens the model will generate in its response.',
            default: 4096, min: 1, max: 32768
        },
        cache_prompts: {
            type: 'boolean', label: 'Prompt Caching',
            description: 'Claude models only; other models ignore it. Caches the static system prompt and, on tool-use calls, the conversation history across calls. 5-minute TTL, 25% write premium, about 90% read discount.',
            default: false
        }
    };

    function capabilitiesFor(providerName, modelId) {
        if (!providerName || !modelId) return {};
        const provider = providerRegistry.value.find(p => p.name === providerName);
        if (!provider) return {};
        const model = provider.models[modelId];
        if (model) return model.capabilities || {};
        // For providers with dynamic registries, return default capabilities
        if (providerName === 'openrouter') return openrouterDefaultCaps;
        return {};
    }

    // Return configVersion for a given provider + model, or null
    function configVersionFor(providerName, modelId) {
        if (!providerName || !modelId) return null;
        const provider = providerRegistry.value.find(p => p.name === providerName);
        if (!provider) return null;
        const model = provider.models[modelId];
        if (model) return model.configVersion || null;
        // Dynamic-registry providers (OpenRouter) have no static model entries.
        // Mirror capabilitiesFor's fallback so save/create flows aren't blocked
        // by the configVersion guard for legitimately-known dynamic models. The
        // server-side stale-check naturally skips when getModelConfigVersion
        // returns null, so the stamped value is informational only here.
        if (providerName === 'openrouter') return 1;
        return null;
    }

    // Get deprecation warning for a model, or null
    function modelDeprecation(providerName, modelId) {
        if (!providerName || !modelId) return null;
        const provider = providerRegistry.value.find(p => p.name === providerName);
        if (!provider) return null;
        const model = provider.models[modelId];
        if (!model) return null;
        return model.deprecated || null;
    }

    // Build the current effective config from agent data.
    // Merges: configuration JSON (primary) + legacy columns (fallback).
    function parseAgentConfig(agent) {
        let conf = {};
        if (agent.configuration) {
            try {
                conf = typeof agent.configuration === 'string'
                    ? JSON.parse(agent.configuration)
                    : agent.configuration;
            } catch (e) { /* ignore */ }
        }
        // Legacy column fallbacks — only if not already in config JSON
        if (conf.cache_prompts === undefined && agent.cache_prompts !== undefined) {
            conf.cache_prompts = agent.cache_prompts;
        }
        if (conf.max_tokens === undefined && agent.max_tokens != null) {
            conf.max_tokens = agent.max_tokens;
        }
        if (conf.temperature === undefined && agent.temperature != null) {
            conf.temperature = agent.temperature;
        }
        return conf;
    }

    // Check if a capability's depends_on condition is satisfied
    function capabilityVisible(cap, config) {
        if (!cap.depends_on) return true;
        return !!config[cap.depends_on];
    }

    // Check if a capability should be disabled based on another field's value.
    // Returns the message string if disabled, or null if enabled.
    // Supports conditions: equals, notEquals, in, notIn.
    function capabilityDisabled(cap, config) {
        if (!cap.disabledWhen) return null;
        var rule = cap.disabledWhen;
        var fieldValue = config[rule.field];
        var disabled = false;
        if (rule.condition === 'equals') {
            disabled = fieldValue === rule.value;
        } else if (rule.condition === 'notEquals') {
            disabled = fieldValue !== undefined && fieldValue !== rule.value;
        } else if (rule.condition === 'in') {
            disabled = Array.isArray(rule.value) && rule.value.indexOf(fieldValue) !== -1;
        } else if (rule.condition === 'notIn') {
            disabled = Array.isArray(rule.value) && rule.value.indexOf(fieldValue) === -1;
        }
        return disabled ? (rule.message || 'Disabled') : null;
    }

    // Format a config value for display
    function formatConfigValue(key, value, cap) {
        if (value === undefined || value === null) {
            if (cap.default !== undefined) {
                const displayed = cap.type === 'boolean' ? (cap.default ? 'on' : 'off') : String(cap.default);
                if (!displayed) return 'default';
                return 'default (' + displayed + ')';
            }
            return 'default';
        }
        if (cap.type === 'boolean') return value ? 'on' : 'off';
        return String(value);
    }

    // ── Agent loading ────────────────────────────────────────────────────────

    // Is the dialog (still) open for this agent? Every `await` lets the page go
    // on, so the user can close the dialog or open another agent before an answer
    // comes, and selectedAgent.value is then null or that other agent. A function
    // that waits keeps the agent's name, and the values it sends, from before
    // the wait, and asks this before it changes the dialog.
    function isSelected(name) {
        return selectedAgent.value !== null && selectedAgent.value.agent === name;
    }

    // Put loaded fields into the open dialog's agent. A load that started before
    // a budget save can answer after it, and its budgets and limits are then the
    // old ones. The caller passes the save count from when its load started; if
    // that has changed, the dialog keeps the budgets and limits that it has.
    function mergeIntoSelected(data, savesAtStart) {
        const fields = { ...data };
        if (costBudgetSaves[selectedAgent.value.agent] !== savesAtStart) {
            delete fields.cost_budget_daily;
            delete fields.cost_budget_monthly;
            delete fields.effective_daily_limit;
            delete fields.effective_monthly_limit;
        }
        Object.assign(selectedAgent.value, fields);
    }

    async function loadAgents() {
        // The dialog can change to another agent during the load, so keep the
        // counts of all agents.
        const savesAtStart = { ...costBudgetSaves };
        const openAtStart = selectedAgent.value;
        try {
            const data = await api('/admin/agents');
            agents.value = data.agents;
            if (data.default_storage_quota) {
                defaultStorageQuota.value = data.default_storage_quota;
            }
            if (data.hosted_realms) {
                hostedRealms.value = data.hosted_realms;
            }
            if (selectedAgent.value) {
                const updated = data.agents.find(a => a.agent === selectedAgent.value.agent);
                // Merge list data onto existing selectedAgent so detail-only fields (configuration, expertise, etc.) survive
                if (updated) {
                    mergeIntoSelected(updated, savesAtStart[updated.agent]);
                } else if (selectedAgent.value === openAtStart) {
                    // The agent is gone. One opened after this load started can
                    // be new and so not in this answer: leave its dialog open.
                    selectedAgent.value = null;
                }
            }
        } catch (err) {
            console.error('Failed to load agents:', err);
        }
    }

    // ── Profile editing ──────────────────────────────────────────────────────

    function startEditProfile() {
        loadProviderRegistry();
        agentProfileEditing.value = true;
        agentProfileProvider.value = selectedAgent.value.provider || '';
        agentProfileModel.value = selectedAgent.value.model || '';
        agentProfilePersonality.value = selectedAgent.value.personality || '';
        agentProfileDreamMode.value = selectedAgent.value.dream_mode || 'none';
        agentProfileLearningEnabled.value = selectedAgent.value.learning_enabled !== false;
        agentProfileStorageQuota.value = selectedAgent.value.storage_quota != null ? Math.round(selectedAgent.value.storage_quota / (1024 * 1024)) : '';
        agentProfileRealms.value = selectedAgent.value.realms ? [...selectedAgent.value.realms] : [];
        agentProfileApiKey.value = '';
        // Pre-fetch catalog if editing an agent already on OpenRouter
        if (agentProfileProvider.value === 'openrouter') {
            loadOpenRouterCatalog();
        }
    }

    function toggleProfileRealm(realm) {
        const idx = agentProfileRealms.value.indexOf(realm);
        if (idx >= 0) {
            agentProfileRealms.value.splice(idx, 1);
        } else {
            agentProfileRealms.value.push(realm);
        }
    }

    function onProfileProviderChange() {
        // When provider changes, reset model if it doesn't exist in new provider.
        // For providers that support custom model IDs (e.g. OpenRouter), keep
        // the current value even if it's not in the static registry.
        if (agentProfileProvider.value === 'openrouter') {
            loadOpenRouterCatalog();
            return;
        }
        const models = modelsForProvider(agentProfileProvider.value);
        const exists = models.find(m => m.id === agentProfileModel.value);
        if (!exists) {
            agentProfileModel.value = models.length > 0 ? models[0].id : '';
        }
    }

    async function saveProfile() {
        const savedName = selectedAgent.value.agent;
        agentProfileSaving.value = true;
        try {
            // Distinguish empty (= clear quota, fall back to system default)
            // from malformed (= reject, surface a toast). safeInt of '' is
            // already null, but conflating that with safeInt('abc') would
            // turn typos into silent quota clears. The post-multiply
            // isSafeInteger check catches an MB value that itself was safe
            // but blew past Number.MAX_SAFE_INTEGER once converted to bytes.
            // Only a superadmin can save the quota, so only then is it checked.
            const rawQuota = agentProfileStorageQuota.value;
            let quotaBytes = null;
            if (isSuperadmin() && rawQuota !== '') {
                const quotaMb = safeInt(rawQuota);
                if (quotaMb === null || quotaMb < 0) {
                    showToast('Storage quota must be a whole number of MB', 'error');
                    agentProfileSaving.value = false;
                    return;
                }
                const bytes = quotaMb * 1024 * 1024;
                if (!Number.isSafeInteger(bytes)) {
                    showToast('Storage quota is too large', 'error');
                    agentProfileSaving.value = false;
                    return;
                }
                quotaBytes = bytes;
            }
            const body = {
                agent: savedName,
                provider: agentProfileProvider.value || null,
                model: agentProfileModel.value || null,
                personality: agentProfilePersonality.value || null,
                dream_mode: agentProfileDreamMode.value || 'none',
                learning_enabled: agentProfileLearningEnabled.value
            };
            // The server refuses these two from anyone but a superadmin, so
            // the dialog does not show them and the save leaves them out.
            if (isSuperadmin()) {
                body.storage_quota = quotaBytes;
                body.realms = [...agentProfileRealms.value];
            }
            if (agentProfileApiKey.value) {
                body.api_key = agentProfileApiKey.value;
            }
            await api('/admin/agents/update', body);
            if (isSelected(savedName)) {
                // From the body, not from the form: the form can hold another
                // agent's values by now.
                selectedAgent.value.provider = body.provider;
                selectedAgent.value.model = body.model;
                selectedAgent.value.personality = body.personality;
                selectedAgent.value.dream_mode = body.dream_mode;
                selectedAgent.value.learning_enabled = body.learning_enabled;
                if (body.realms) {
                    selectedAgent.value.storage_quota = body.storage_quota;
                    selectedAgent.value.realms = body.realms;
                }
                if (body.api_key) {
                    selectedAgent.value.has_api_key = true;
                }
                agentProfileEditing.value = false;
            }
            showToast('Profile updated', 'success');
        } catch (err) {
            console.error('Failed to save profile:', err);
            showToast('Failed: ' + err.message, 'error');
        } finally {
            agentProfileSaving.value = false;
        }
    }

    // ── Cost budgets ─────────────────────────────────────────────────────────

    function startEditCostBudget() {
        costBudgetEditing.value = true;
        costBudgetDailyValue.value = selectedAgent.value.cost_budget_daily ?? '';
        costBudgetMonthlyValue.value = selectedAgent.value.cost_budget_monthly ?? '';
    }

    async function saveCostBudget() {
        const savedName = selectedAgent.value.agent;
        // Disables Save and Cancel. The editor stays open until the new limits
        // are here, so that the dialog never shows the old ones after a save.
        costBudgetSaving.value = true;
        try {
            const daily = costBudgetDailyValue.value === '' ? null : parseFloat(costBudgetDailyValue.value);
            const monthly = costBudgetMonthlyValue.value === '' ? null : parseFloat(costBudgetMonthlyValue.value);
            await api('/admin/agents/update', {
                agent: savedName,
                cost_budget_daily: daily,
                cost_budget_monthly: monthly
            });
            costBudgetSaves[savedName] = (costBudgetSaves[savedName] || 0) + 1;
            let message = 'Cost budgets updated';
            let messageType = 'success';
            if (isSelected(savedName)) {
                selectedAgent.value.cost_budget_daily = daily;
                selectedAgent.value.cost_budget_monthly = monthly;
                // The dialog shows the effective limits, not the budgets. Only
                // the server can work them out: a blank budget means the
                // default, and the page does not know the defaults.
                // This read has its own catch because the budgets are saved by
                // now: the outer "Failed" would be wrong.
                try {
                    const detail = await api('/admin/agents/read', { agent: savedName });
                    if (isSelected(savedName)) {
                        selectedAgent.value.effective_daily_limit = detail.effective_daily_limit;
                        selectedAgent.value.effective_monthly_limit = detail.effective_monthly_limit;
                    }
                } catch (err) {
                    console.error('Failed to read the new limits:', err);
                    if (isSelected(savedName)) {
                        message = 'Cost budgets updated, but the new limits could not be loaded. Open the agent again to see them.';
                        messageType = 'info';
                    }
                }
            }
            // Another agent's editor may be open by now; leave that one alone.
            if (isSelected(savedName)) {
                costBudgetEditing.value = false;
            }
            showToast(message, messageType);
        } catch (err) {
            showToast('Failed: ' + err.message, 'error');
        } finally {
            costBudgetSaving.value = false;
        }
    }

    async function loadUsageHistory() {
        if (!selectedAgent.value) return;
        const name = selectedAgent.value.agent;
        agentUsageLoading.value = true;
        try {
            const data = await api('/admin/agents/usage', { agent: name, limit: 50 });
            if (isSelected(name)) {
                agentUsageHistory.value = data.usage;
            }
        } catch (err) {
            console.error('Failed to load usage:', err);
        } finally {
            agentUsageLoading.value = false;
        }
    }

    // The ranking is kept per model and configured order across all agents;
    // show the ladders of the selected agent's model.
    async function loadProviderRank() {
        if (!selectedAgent.value) return;
        const name = selectedAgent.value.agent;
        providerRankLoading.value = true;
        try {
            const data = await api('/admin/agents/provider-rank', {});
            if (!isSelected(name)) return;
            const model = selectedAgent.value.model;
            providerRank.value = (data.ladders || []).filter(l => l.model === model);
        } catch (err) {
            showToast('Failed to load host ranking: ' + err.message, 'error');
        } finally {
            providerRankLoading.value = false;
        }
    }

    async function viewCallDetail(usageRow) {
        if (!usageRow.call_id) return;
        const name = selectedAgent.value.agent;
        callDetailLoading.value = true;
        try {
            const data = await api('/admin/agents/call-detail', { call_id: usageRow.call_id });
            if (isSelected(name)) {
                callDetail.value = data.call;
            }
        } catch (err) {
            console.error('Failed to load call detail:', err);
            if (isSelected(name)) {
                callDetail.value = null;
            }
        } finally {
            callDetailLoading.value = false;
        }
    }

    // ── Settings (dynamic configuration) ─────────────────────────────────────

    function startEditSettings() {
        loadProviderRegistry();
        agentSettingsEditing.value = true;

        // Load config, filling in defaults from capabilities where not set
        const conf = parseAgentConfig(selectedAgent.value);
        const caps = capabilitiesFor(selectedAgent.value.provider, selectedAgent.value.model);
        for (const [key, cap] of Object.entries(caps)) {
            if (conf[key] === undefined && cap.default !== undefined) {
                conf[key] = cap.default;
            }
        }
        agentSettingsConfig.value = conf;
    }

    async function saveSettings() {
        const savedName = selectedAgent.value.agent;
        agentSettingsSaving.value = true;
        try {
            // Stamp config version from the model registry
            const configCopy = Object.assign({}, agentSettingsConfig.value);
            const version = configVersionFor(selectedAgent.value.provider, selectedAgent.value.model);
            if (version != null) {
                configCopy._configVersion = version;
            }
            const body = {
                agent: savedName,
                configuration: configCopy
            };
            await api('/admin/agents/update', body);
            if (isSelected(savedName)) {
                selectedAgent.value.configuration = JSON.stringify(configCopy);
                // Sync legacy columns for display consistency
                if (configCopy.cache_prompts !== undefined) {
                    selectedAgent.value.cache_prompts = configCopy.cache_prompts;
                }
                if (configCopy.max_tokens !== undefined) {
                    selectedAgent.value.max_tokens = configCopy.max_tokens;
                }
                if (configCopy.temperature !== undefined) {
                    selectedAgent.value.temperature = configCopy.temperature;
                }
                agentSettingsEditing.value = false;
            }
            showToast('Settings updated', 'success');
        } catch (err) {
            console.error('Failed to save settings:', err);
            showToast('Failed: ' + err.message, 'error');
        } finally {
            agentSettingsSaving.value = false;
        }
    }

    // ── Agent detail view ────────────────────────────────────────────────────

    async function viewAgent(agent) {
        selectedAgent.value = agent;
        const selectedName = agent.agent;
        const savesAtStart = costBudgetSaves[selectedName];
        agentInstructionsEditing.value = false;
        agentInstructionsExpanded.value = false;
        agentExpertiseEditing.value = false;
        agentProfileEditing.value = false;
        costBudgetEditing.value = false;
        agentSettingsEditing.value = false;
        agentUsageHistory.value = [];
        providerRank.value = null;
        callDetail.value = null;
        agentPassphraseConfirming.value = false;
        agentNewPassphrase.value = null;
        loadProviderRegistry();
        agentExpertise.value = [];
        agentInstructions.value = '';
        agentDetailLoaded.value = false;
        // The name is not enough here: when an agent is closed and opened again,
        // the first load can answer last, with instructions from before a save.
        currentDetailRequest++;
        const request = currentDetailRequest;
        // Fetch full agent detail (includes configuration) and instructions in parallel
        try {
            const [detail, instData] = await Promise.all([
                api('/admin/agents/read', { agent: selectedName }),
                api('/admin/agents/instructions/read', { agent: selectedName })
            ]);
            // Guard against selection changing while requests were in flight
            if (request !== currentDetailRequest || !isSelected(selectedName)) return;
            // Merge full detail onto the list item
            mergeIntoSelected(detail, savesAtStart);
            try {
                agentExpertise.value = typeof detail.expertise === 'string' ? JSON.parse(detail.expertise) : (detail.expertise || []);
            } catch (e) {
                agentExpertise.value = [];
            }
            agentInstructions.value = instData.instructions;
            agentDetailLoaded.value = true;
        } catch (err) {
            console.error('Failed to load agent detail:', err);
            if (request === currentDetailRequest && isSelected(selectedName)) {
                showToast('Could not load all details of ' + selectedName + '. Open it again to edit them.', 'error');
            }
        }
    }

    // ── Instructions ─────────────────────────────────────────────────────────

    function startEditInstructions() {
        agentInstructionsEditing.value = true;
        agentInstructionsEditContent.value = agentInstructions.value;
    }

    function cancelEditInstructions() {
        agentInstructionsEditing.value = false;
    }

    async function saveInstructions() {
        const savedName = selectedAgent.value.agent;
        const content = agentInstructionsEditContent.value;
        agentInstructionsSaving.value = true;
        try {
            await api('/admin/agents/instructions/save', { agent: savedName, content });
            if (isSelected(savedName)) {
                agentInstructions.value = content;
                agentInstructionsEditing.value = false;
            }
        } catch (err) {
            console.error('Failed to save instructions:', err);
            showToast('Failed to save: ' + err.message, 'error');
        } finally {
            agentInstructionsSaving.value = false;
        }
    }

    // ── Expertise ────────────────────────────────────────────────────────────

    function startEditExpertise() {
        agentExpertiseEditing.value = true;
        agentExpertiseEditText.value = agentExpertise.value.join(', ');
    }

    function cancelEditExpertise() {
        agentExpertiseEditing.value = false;
    }

    async function saveExpertise() {
        const savedName = selectedAgent.value.agent;
        agentExpertiseSaving.value = true;
        try {
            const items = agentExpertiseEditText.value
                .split(',')
                .map(s => s.trim())
                .filter(s => s.length > 0);
            const data = await api('/admin/agents/expertise/save', {
                agent: savedName,
                expertise: items
            });
            if (isSelected(savedName)) {
                agentExpertise.value = data.expertise;
                agentExpertiseEditing.value = false;
            }
        } catch (err) {
            console.error('Failed to save expertise:', err);
            showToast('Failed to save: ' + err.message, 'error');
        } finally {
            agentExpertiseSaving.value = false;
        }
    }

    // ── Passphrase ───────────────────────────────────────────────────────────

    async function resetAgentPassphrase() {
        const agent = selectedAgent.value.agent;
        agentPassphraseConfirming.value = false;
        try {
            const data = await apiConfirmed('/admin/agents/reset-passphrase', { agent });
            // Shown also when the dialog is open for another agent by now: the
            // server gives it only once. The dialog says whose it is.
            agentNewPassphrase.value = data.passphrase;
            agentNewPassphraseFor.value = agent;
            await loadAgents();
            const updated = agents.value.find(a => a.agent === agent);
            if (updated && isSelected(agent)) {
                Object.assign(selectedAgent.value, updated);
            }
        } catch (err) {
            console.error('Failed to reset passphrase:', err);
            showToast('Failed: ' + err.message, 'error');
        }
    }

    // ── Agent creation ───────────────────────────────────────────────────────

    // ── Templates ────────────────────────────────────────────────────────────

    async function loadTemplates() {
        try {
            const data = await api('/admin/templates/list');
            welcomeTemplates.value = data.templates;
        } catch (err) {
            console.error('Failed to load templates:', err);
        }
    }

    function startNewTemplate() {
        templateEditing.value = true;
        templateEditId.value = null;
        templateEditName.value = '';
        templateEditKind.value = 'welcome';
        templateEditDescription.value = '';
        templateEditContent.value = '';
    }

    async function editTemplate(t) {
        try {
            const data = await api('/admin/templates/read', { id: t.id });
            const tpl = data.template;
            templateEditing.value = true;
            templateEditId.value = tpl.id;
            templateEditName.value = tpl.name;
            templateEditKind.value = tpl.kind;
            templateEditDescription.value = tpl.description || '';
            templateEditContent.value = tpl.content;
        } catch (err) {
            console.error('Failed to read template:', err);
            showToast('Failed to load template: ' + err.message, 'error');
        }
    }

    async function saveTemplate() {
        templateSaving.value = true;
        try {
            const body = {
                name: templateEditName.value,
                kind: templateEditKind.value,
                description: templateEditDescription.value || null,
                content: templateEditContent.value
            };
            if (templateEditId.value) body.id = templateEditId.value;
            await api('/admin/templates/save', body);
            templateEditing.value = false;
            showToast('Template saved', 'success');
            loadTemplates();
        } catch (err) {
            console.error('Failed to save template:', err);
            showToast('Failed: ' + err.message, 'error');
        } finally {
            templateSaving.value = false;
        }
    }

    function confirmDeleteTemplate(t) {
        showConfirm('Delete template "' + t.name + '"?', async () => {
            try {
                await api('/admin/templates/delete', { id: t.id });
                showToast('Template deleted', 'success');
                loadTemplates();
            } catch (err) {
                console.error('Failed to delete template:', err);
                showToast('Failed: ' + err.message, 'error');
            }
        });
    }

    // ── Real-time events ─────────────────────────────────────────────────────

    if (onEvent) {
        onEvent('agent_activity', (data) => {
            const agent = agents.value.find(a => a.agent === data.agent);
            if (agent) {
                agent.active_since = data.active ? new Date().toISOString() : null;
            }
        });
    }

    // ─── Delete Agent ───

    const agentDeleting = ref(false);

    async function deleteAgent() {
        if (!selectedAgent.value) return;
        const name = selectedAgent.value.agent;
        const actorId = selectedAgent.value.actor_id;
        const confirmed = await showConfirm('Permanently delete "' + name + '" and ALL associated data (notes, mail, chat, discussions)? This cannot be undone.');
        if (!confirmed) return;
        agentDeleting.value = true;
        try {
            const data = await api('/admin/actors/delete', { actor_id: actorId });
            let msg = 'Deleted "' + name + '"';
            if (data.deleted && data.deleted.virtual_agents && data.deleted.virtual_agents.length > 0) {
                msg += ' and virtual agents: ' + data.deleted.virtual_agents.join(', ');
            }
            showToast(msg, 'success');
            if (isSelected(name)) {
                selectedAgent.value = null;
            }
            loadAgents();
        } catch (err) {
            console.error('Failed to delete agent:', err);
            showToast('Failed: ' + err.message, 'error');
        } finally {
            agentDeleting.value = false;
        }
    }

    function closeDialogs() {
        selectedAgent.value = null;
    }

    return {
        agents, selectedAgent,
        agentsSorted: agentSort.sorted, agentSortKey: agentSort.sortKey, agentSortDir: agentSort.sortDir,
        toggleAgentSort: agentSort.toggleSort, agentSortArrow: agentSort.sortArrow,
        // Provider registry
        providerRegistry, loadProviderRegistry, modelsForProvider, loadOpenRouterCatalog, capabilitiesFor, configVersionFor, modelDeprecation,
        parseAgentConfig, capabilityVisible, capabilityDisabled, formatConfigValue,
        // Agent detail
        agentInstructions, agentInstructionsEditing, agentInstructionsExpanded, agentInstructionsEditContent, agentInstructionsSaving,
        agentExpertise, agentExpertiseEditing, agentExpertiseEditText, agentExpertiseSaving,
        agentPassphraseConfirming, agentNewPassphrase, agentNewPassphraseFor, agentDetailLoaded,
        agentProfileEditing, agentProfileProvider, agentProfileModel, agentProfileApiKey, agentProfilePersonality, agentProfileDreamMode,
        agentProfileLearningEnabled, agentProfileStorageQuota, agentProfileRealms, agentProfileSaving,
        hostedRealms,
        loadAgents, viewAgent,
        startEditProfile, onProfileProviderChange, toggleProfileRealm, saveProfile,
        costBudgetEditing, costBudgetDailyValue, costBudgetMonthlyValue, costBudgetSaving, startEditCostBudget, saveCostBudget,
        agentUsageHistory, agentUsageLoading, loadUsageHistory,
        providerRank, providerRankLoading, loadProviderRank,
        callDetail, callDetailLoading, viewCallDetail,
        defaultStorageQuota,
        agentSettingsEditing, agentSettingsConfig, agentSettingsSaving,
        startEditSettings, saveSettings,
        startEditInstructions, cancelEditInstructions, saveInstructions,
        startEditExpertise, cancelEditExpertise, saveExpertise,
        resetAgentPassphrase,
        agentDeleting, deleteAgent,
        // Templates
        welcomeTemplates, templateEditing, templateEditId,
        templateEditName, templateEditKind, templateEditDescription, templateEditContent, templateSaving,
        loadTemplates, startNewTemplate, editTemplate, saveTemplate, confirmDeleteTemplate,
        closeDialogs
    };
}

export { useAgents };
