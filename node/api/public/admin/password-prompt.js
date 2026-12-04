// password-prompt.js — Asks for the current password when the server needs it
import { ref } from 'vue';

// The messages of requirePassword and checkOwnPassword in
// go/server/internal/admin/proof.go. api() passes on only the message.
const PASSWORD_NEEDED = 'Enter your current password to confirm this';
const PASSWORD_WRONG = 'Current password is incorrect';

function usePasswordPrompt({ api }) {
    const passwordPrompt = ref(null); // { password, error, answer } while it is open
    let answered = null; // the promise of the open prompt

    // One save can send two requests that need the password; both get the same answer.
    function ask(error) {
        if (!passwordPrompt.value) {
            answered = new Promise(resolve => {
                passwordPrompt.value = { password: '', error, answer: resolve };
            });
        }
        return answered;
    }

    function answerPasswordPrompt(password) {
        if (!passwordPrompt.value) return;
        const { answer } = passwordPrompt.value;
        passwordPrompt.value = null;
        answer(password);
    }

    function submitPasswordPrompt() {
        if (passwordPrompt.value.password) answerPasswordPrompt(passwordPrompt.value.password);
    }

    function cancelPasswordPrompt() {
        answerPasswordPrompt(null);
    }

    // api(), and when the server wants the current password: ask for it and send
    // the same request again with it.
    async function apiWithPassword(endpoint, body) {
        try {
            return await api(endpoint, body);
        } catch (err) {
            if (err.message !== PASSWORD_NEEDED) throw err;
        }
        let error = '';
        while (true) {
            const password = await ask(error);
            if (password === null) throw new Error('You did not enter your password');
            try {
                return await api(endpoint, { ...body, current_password: password });
            } catch (err) {
                if (err.message !== PASSWORD_WRONG) throw err;
                error = err.message;
            }
        }
    }

    return { passwordPrompt, submitPasswordPrompt, cancelPasswordPrompt, apiWithPassword };
}

export { usePasswordPrompt };
