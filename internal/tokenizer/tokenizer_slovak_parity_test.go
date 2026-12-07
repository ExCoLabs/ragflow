//
//  Copyright 2026 The InfiniFlow Authors. All Rights Reserved.
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.

package tokenizer

import "testing"

// TestTokenize_SlovakCzechStemThenFoldParity pins the Slovak/Czech tokens the
// ExCoLabs fork indexed with (light stemmer on the accented token, then
// diacritic fold). Upstream folds first and does not stem; any drift here
// silently breaks matching against existing indexes. Expected strings were
// produced by the fork's analyzer before the upstream sync.
func TestTokenize_SlovakCzechStemThenFoldParity(t *testing.T) {
	prepareCloseRaceTest(t)
	if err := Init(smallPoolConfig()); err != nil {
		t.Fatalf("Failed to initialize pool: %v", err)
	}
	defer Close()

	tests := []struct {
		lang  string
		input string
		want  string
	}{
		{"Slovak", "ČESKÁ ŠKODA Žilina príprava projektovej dokumentácie", "cesk skod zilin priprav projekt dokumentaci"},
		{"Slovak", "Ľudovít Štúr ĎAKUJEME ŤAŽKÝ ŇUFÁK ÔSMY ÄNO Ŕ Ĺ", "ludovit stur dakujem tazk nufak osm ano r l"},
		{"Slovak", "Rekapitulácia objektov stavby: SO 01 BYTOVÝ OBJEKT, cena bez DPH 17 924 395,00 €", "rekapitulaci objekt stavb so 01 bytov objekt cen bez dph 17 924 395 00"},
		{"Slovak", "Protokol o odovzdaní a prevzatí diela č. 2018/055 – Statika E1.2, výkres D.1.2.3", "protokol o odovzdan a prevzat diel c 2018 055 statik e1 2 vyk d1 23"},
		{"Slovak", "Stavebné povolenie (rozhodnutie) bolo vydané 12.3.2024; námietky účastníkov konania", "stavebn povoleni rozhodnuti bol vydan 123 2024 namietk ucastnik konani"},
		{"Slovak", "Привет мир ПРИВЕТ Москва and English words Running Houses", "Привет мир ПРИВЕТ Москва and english words running hou"},
		{"Slovak", "中文混合 slovenčina 学习 tiếng Việt naïve café ŁÓDŹ Straße İstanbul", "中文 混合 slovenk 学习 ti ế ng vi ệ t naiv caf łodz straß istanbul"},
		{"Slovak", "požiarnobezpečnostné riešenie stavby PBRS, únikové cesty, požiarne úseky", "poziarnobezpecnostn rieseni stavb pbrs unik cest poziarn usek"},
		{"Slovak", "ÚDAJE O STAVBE A STAVENISKU, Objednávateľ: Mesto Bratislava, Zhotoviteľ: XYZ s.r.o.", "udaj o stavb a stavenisku objednavatel mest bratislav zhotovitel xyz s r o"},
		{"Slovak", "https://example.sk/dokumenty/výkres_01.pdf user@firma.sk tel. +421 905 123 456", "https exampl sk dokument vyk _ 01 pdf user firm sk tel 421 905 123 456"},
		{"Czech", "ČESKÁ REPUBLIKA Příprava projektové dokumentace, ŘEŠENÍ, Ůčet ěščřžýáíé", "cesk republik priprav projekt dokumentak resen ucet escrzyai"},
		{"Czech", "Stavební povolení bylo vydáno; ŽÁDOST o změnu stavby před dokončením", "stavebn povolen byl vydan zadost o zmen stavb pred dokoncen"},
		{"Slovak", "ŠÔŠÔŠÔŠÔŠÔŠÔŠÔŠÔŠÔŠÔ ŠTATISTIKA štatistiky štatistikám štatistický", "sosososososososososo statistik statistik statistik statistick"},
		{"Slovak", "a-b_c d.e 3.14 1,5m² 2×3 50% (x) [y] {z} \"úvodzovky\" „slovenské“ ‚jednoduché‘", "ab _ c d e3 14 1 5m ² 23 50 x y z uvodzovk slovensk jednoduch"},
	}
	for _, tt := range tests {
		got, err := New(tt.lang).Tokenize(tt.input)
		if err != nil {
			t.Fatalf("Tokenize(%s, %q) unexpected error: %v", tt.lang, tt.input, err)
		}
		if got != tt.want {
			t.Errorf("Tokenize(%s, %q) = %q, want %q", tt.lang, tt.input, got, tt.want)
		}
	}
}
