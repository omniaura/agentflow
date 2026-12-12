/*
Copyright © 2024 Omni Aura peyton@omniaura.co

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package gen

import (
	"github.com/omniaura/agentflow/cfg"
	"github.com/omniaura/agentflow/cmd/af/gen/prompts"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func CMD() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gen",
		Short: "Generate code from .af files",
	}
	cmd.PersistentFlags().IntVar(&cfg.MaxLineLen, "max-line-len", 80, "Maximum line length")
	viper.BindPFlag("max-line-len", cmd.PersistentFlags().Lookup("max-line-len"))
	cmd.AddCommand(prompts.CMD(), mcpCommand())
	return cmd
}
