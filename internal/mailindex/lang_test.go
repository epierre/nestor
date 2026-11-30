package mailindex

import "testing"

func TestDetectLanguage(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{
			name: "french email",
			text: "Bonjour, vous trouverez ci-joint votre facture d'électricité pour le mois de janvier. Merci et cordialement.",
			want: LangFrench,
		},
		{
			name: "english email",
			text: "Hello, please find attached the invoice for your review. Thanks and regards, the billing team.",
			want: LangEnglish,
		},
		{
			name: "german email",
			text: "Hallo, anbei finden Sie Ihre Rechnung für Januar. Bitte überprüfen Sie den Betrag. Vielen Dank und mit freundlichen Grüßen.",
			want: LangGerman,
		},
		{
			name: "short or code-only fallback",
			text: "INV-2025-8492 OK",
			want: LangSimple,
		},
		{
			name: "empty fallback",
			text: "",
			want: LangSimple,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DetectLanguage(tt.text); got != tt.want {
				t.Errorf("DetectLanguage(%q) = %q, want %q", tt.text, got, tt.want)
			}
		})
	}
}
